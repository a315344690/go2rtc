package xiaomi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type hostTransport http.HandlerFunc

func (f hostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f(w, req)
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	res := w.Result()
	res.Request = req
	return res, nil
}

func withQRTransport(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	qrBaseTransport = hostTransport(h)
	pollTimeout := qrPollTimeout
	qrPollTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		qrBaseTransport = nil
		qrPollTimeout = pollTimeout
	})
}

const testLP = "https://lp.account.xiaomi.com/lp/s/abc"

func qrHandler(t *testing.T, lp func(w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ua := r.Header.Get("User-Agent"); !strings.HasPrefix(ua, "Android-15-") {
			t.Errorf("User-Agent = %q", ua)
		}

		switch r.URL.Host + r.URL.Path {
		case "account.xiaomi.com/pass/serviceLogin":
			if c := r.Header.Get("Cookie"); !strings.Contains(c, "deviceId=") {
				t.Errorf("serviceLogin Cookie = %q, want deviceId", c)
			}
			_, _ = w.Write([]byte(`&&&START&&&{"code":70016,"location":"https://account.xiaomi.com/fe/service/login?sid=xiaomiio&callback=https%3A%2F%2Fsts.api.io.mi.com%2Fsts&qs=%253Fsid%253Dxiaomiio"}`))

		case "account.xiaomi.com/longPolling/loginUrl":
			q := r.URL.Query()
			if q.Get("sid") != "xiaomiio" || q.Get("_qrsize") != "240" || q.Get("callback") == "" {
				t.Errorf("loginUrl query = %v", q)
			}
			_, _ = w.Write([]byte(`&&&START&&&{"code":0,"loginUrl":"https://account.xiaomi.com/longPolling/login?ticket=1","lp":"` + testLP + `","timeout":300}`))

		case "lp.account.xiaomi.com/lp/s/abc":
			lp(w, r)

		case "sts.api.io.mi.com/sts":
			http.SetCookie(w, &http.Cookie{Name: "userId", Value: "42"})
			if r.URL.Query().Get("nocuid") == "" {
				http.SetCookie(w, &http.Cookie{Name: "cUserId", Value: "c42"})
			}
			http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "st"})
			_, _ = w.Write([]byte("ok"))

		default:
			t.Errorf("unexpected request: %s", r.URL)
			http.NotFound(w, r)
		}
	}
}

const lpSuccess = `&&&START&&&{"code":0,"location":"https://sts.api.io.mi.com/sts?d=1","ssecurity":"c2VjcmV0","passToken":"V1:pt","userId":42}`

func TestQRLogin(t *testing.T) {
	var polls atomic.Int32

	withQRTransport(t, qrHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch polls.Add(1) {
		case 1: // quiet long poll
			<-r.Context().Done()
		case 2: // network glitch
			w.WriteHeader(http.StatusBadGateway)
		case 3: // not scanned yet
			_, _ = w.Write([]byte(`&&&START&&&{"code":700,"desc":"waiting"}`))
		default:
			_, _ = w.Write([]byte(lpSuccess))
		}
	}))

	login, err := StartQRLogin(context.Background(), "xiaomiio")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(login.QRPNG, []byte("\x89PNG")) {
		t.Fatal("QRPNG is not a PNG")
	}
	if login.LoginURL != "https://account.xiaomi.com/longPolling/login?ticket=1" {
		t.Fatalf("LoginURL = %q", login.LoginURL)
	}

	cloud, err := login.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := polls.Load(); got != 4 {
		t.Fatalf("polls = %d, want 4", got)
	}

	s := cloud.Session()
	if s == nil {
		t.Fatal("Session() = nil")
	}
	if s.UserID != "42" || s.CUserID != "c42" || s.ServiceToken != "st" || s.PassToken != "V1:pt" ||
		string(s.Ssecurity) != "secret" || s.DeviceID == "" || s.PassO == "" || s.UA == "" {
		t.Fatalf("Session() = %+v", s)
	}
}

func TestQRLoginRejected(t *testing.T) {
	withQRTransport(t, qrHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))

	login, err := StartQRLogin(context.Background(), "xiaomiio")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = login.Wait(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("Wait() error = %v, want 403", err)
	}
}

func TestQRLoginExpired(t *testing.T) {
	withQRTransport(t, qrHandler(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))

	login, err := StartQRLogin(context.Background(), "xiaomiio")
	if err != nil {
		t.Fatal(err)
	}
	login.created = time.Now().Add(-QRLoginTTL + 100*time.Millisecond)

	if _, err = login.Wait(context.Background()); !errors.Is(err, ErrQRExpired) {
		t.Fatalf("Wait() error = %v, want ErrQRExpired", err)
	}
}

func TestQRLoginCancel(t *testing.T) {
	withQRTransport(t, qrHandler(t, func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))

	login, err := StartQRLogin(context.Background(), "xiaomiio")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	if _, err = login.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait() error = %v, want context.Canceled", err)
	}
}

func TestSessionRoundTrip(t *testing.T) {
	in := &Session{
		UserID: "42", CUserID: "c42", ServiceToken: "st", Ssecurity: []byte("secret"),
		PassToken: "V1:pt", DeviceID: "dev", PassO: "po", UA: "ua",
	}
	out := NewCloudFromSession("xiaomiio", in).Session()
	if out.UserID != in.UserID || out.CUserID != in.CUserID || out.ServiceToken != in.ServiceToken ||
		!bytes.Equal(out.Ssecurity, in.Ssecurity) || out.PassToken != in.PassToken ||
		out.DeviceID != in.DeviceID || out.PassO != in.PassO || out.UA != in.UA {
		t.Fatalf("Session() = %+v, want %+v", out, in)
	}
}

func TestSessionTransportCookie(t *testing.T) {
	var got string
	tr := &sessionTransport{
		deviceID: "dev", passO: "po", ua: "ua",
		base: hostTransport(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("Cookie")
		}),
	}

	req, _ := http.NewRequest("GET", "https://account.xiaomi.com/pass/serviceLogin", nil)
	req.Header.Set("Cookie", "userId=42; passToken=V1:pt")
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if want := "userId=42; passToken=V1:pt; deviceId=dev; pass_o=po; uLocale=zh_CN"; got != want {
		t.Fatalf("Cookie = %q, want %q", got, want)
	}
	if req.Header.Get("Cookie") != "userId=42; passToken=V1:pt" {
		t.Fatal("original request was modified")
	}

	req, _ = http.NewRequest("GET", "https://api.io.mi.com/app/x", nil)
	req.Header.Set("Cookie", "serviceToken=st")
	_, _ = tr.RoundTrip(req)
	if got != "serviceToken=st" {
		t.Fatalf("api Cookie = %q, want no deviceId", got)
	}
}

func TestIsAuthError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("401 Unauthorized"), true},
		{errors.New("403 Forbidden"), true},
		{errors.New("xiaomi: auth err"), true},
		{errors.New("xiaomi: invalid signature"), true},
		{errors.New("xiaomi: device offline"), false},
		{errors.New("500 Internal Server Error"), false},
		{errors.New("dial tcp: timeout"), false},
	}
	for _, tt := range tests {
		if got := IsAuthError(tt.err); got != tt.want {
			t.Errorf("IsAuthError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestQRLoginCUserIDFromJSON(t *testing.T) {
	withQRTransport(t, qrHandler(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`&&&START&&&{"code":0,"location":"https://sts.api.io.mi.com/sts?nocuid=1","ssecurity":"c2VjcmV0","passToken":"V1:pt","userId":42,"cUserId":"cj42"}`))
	}))

	login, err := StartQRLogin(context.Background(), "xiaomiio")
	if err != nil {
		t.Fatal(err)
	}
	cloud, err := login.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := cloud.Session().CUserID; got != "cj42" {
		t.Fatalf("CUserID = %q, want %q", got, "cj42")
	}
}
