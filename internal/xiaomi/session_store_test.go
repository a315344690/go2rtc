package xiaomi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/AlexxIT/go2rtc/pkg/xiaomi"
)

type fakeCloud struct {
	sess       xiaomi.Session
	refreshErr error
	refreshes  *atomic.Int32
	requests   *atomic.Int32
	alwaysAuth bool // auth error even after refresh
}

func (f *fakeCloud) Request(_, _, _ string, _ map[string]string) ([]byte, error) {
	if f.requests != nil {
		f.requests.Add(1)
	}
	if f.sess.ServiceToken == "old" || f.alwaysAuth {
		return nil, errors.New("401 Unauthorized")
	}
	return []byte("ok"), nil
}

func (f *fakeCloud) Refresh() error {
	f.refreshes.Add(1)
	if f.refreshErr != nil {
		return f.refreshErr
	}
	f.sess.ServiceToken = "new"
	return nil
}

func (f *fakeCloud) Session() *xiaomi.Session {
	s := f.sess
	return &s
}

func useFakeClouds(t *testing.T, refreshErr error) *atomic.Int32 {
	return useFakeCloudsOpts(t, refreshErr, false, nil)
}

func useFakeCloudsOpts(t *testing.T, refreshErr error, alwaysAuth bool, requests *atomic.Int32) *atomic.Int32 {
	t.Helper()
	var refreshes atomic.Int32
	orig := newCloudFromSession
	newCloudFromSession = func(sess *xiaomi.Session) cloudAPI {
		return &fakeCloud{sess: *sess, refreshErr: refreshErr, refreshes: &refreshes, alwaysAuth: alwaysAuth, requests: requests}
	}
	t.Cleanup(func() { newCloudFromSession = orig })
	return &refreshes
}

func testSession(id, token string) *xiaomi.Session {
	return &xiaomi.Session{UserID: id, CUserID: "c" + id, ServiceToken: token, Ssecurity: []byte("secret"), PassToken: "pt", DeviceID: "dev", UA: "ua"}
}

func TestSessionStoreSaveLoad(t *testing.T) {
	useFakeClouds(t, nil)

	path := filepath.Join(t.TempDir(), "sub", "xiaomi_session.json")
	s := newSessionStore(path)

	if _, err := s.upsert(&fakeCloud{sess: *testSession("1", "a")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.upsert(&fakeCloud{sess: *testSession("2", "b")}); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("perm = %o, want 600", perm)
	}

	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("dir has %d entries, want only the session file", len(entries))
	}

	s2 := newSessionStore(path)
	if err = s2.load(); err != nil {
		t.Fatal(err)
	}
	if got := s2.accounts["2"]; got == nil || got.ServiceToken != "b" || string(got.Ssecurity) != "secret" {
		t.Fatalf("loaded = %+v", got)
	}

	if err = s2.remove("1"); err != nil {
		t.Fatal(err)
	}
	s3 := newSessionStore(path)
	_ = s3.load()
	if list := s3.list(); len(list) != 1 || list[0].ID != "2" {
		t.Fatalf("list = %+v", list)
	}
}

func TestSessionStoreLoadMissing(t *testing.T) {
	s := newSessionStore(filepath.Join(t.TempDir(), "none.json"))
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cloud("1"); !errors.Is(err, errNoSession) {
		t.Fatalf("cloud() error = %v, want errNoSession", err)
	}
}

func TestSessionStoreRefreshOnce(t *testing.T) {
	refreshes := useFakeClouds(t, nil)

	path := filepath.Join(t.TempDir(), "xiaomi_session.json")
	s := newSessionStore(path)
	s.accounts["1"] = testSession("1", "old")

	call := func(c cloudAPI) ([]byte, error) { return c.Request("", "", "", nil) }

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := s.request("1", call); err != nil || string(res) != "ok" {
				t.Errorf("request() = %s, %v", res, err)
			}
		}()
	}
	wg.Wait()

	if got := refreshes.Load(); got != 1 {
		t.Fatalf("refreshes = %d, want 1", got)
	}

	s2 := newSessionStore(path)
	_ = s2.load()
	if got := s2.accounts["1"]; got == nil || got.ServiceToken != "new" {
		t.Fatalf("saved session = %+v, want refreshed token", got)
	}
}

func TestSessionStoreRefreshFail(t *testing.T) {
	refreshes := useFakeClouds(t, errors.New("xiaomi: passToken expired"))

	s := newSessionStore(filepath.Join(t.TempDir(), "xiaomi_session.json"))
	s.accounts["1"] = testSession("1", "old")

	_, err := s.request("1", func(c cloudAPI) ([]byte, error) { return c.Request("", "", "", nil) })
	if err == nil {
		t.Fatal("request() succeeded unexpectedly")
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("refreshes = %d, want 1", got)
	}
	if list := s.list(); len(list) != 1 || !list[0].Expired {
		t.Fatalf("list = %+v, want expired", list)
	}
}

func TestSessionStoreNoRefreshOnOtherErrors(t *testing.T) {
	refreshes := useFakeClouds(t, nil)

	s := newSessionStore(filepath.Join(t.TempDir(), "xiaomi_session.json"))
	s.accounts["1"] = testSession("1", "a")

	_, err := s.request("1", func(cloudAPI) ([]byte, error) { return nil, errors.New("xiaomi: device offline") })
	if err == nil || refreshes.Load() != 0 {
		t.Fatalf("err = %v, refreshes = %d", err, refreshes.Load())
	}
}

func TestAPIGate(t *testing.T) {
	tests := []struct {
		addr string
		auth bool
		want bool
	}{
		{"127.0.0.1:5000", false, true},
		{"[::1]:5000", false, true},
		{"@", false, true},
		{"192.168.1.10:5000", false, false},
		{"192.168.1.10:5000", true, true},
	}
	for _, tt := range tests {
		apiAuthEnabled = tt.auth
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/xiaomi", nil)
		r.RemoteAddr = tt.addr
		got := apiGate(w, r)
		if got != tt.want || (!got && w.Code != http.StatusForbidden) {
			t.Errorf("apiGate(%s, auth=%v) = %v (%d), want %v", tt.addr, tt.auth, got, w.Code, tt.want)
		}
	}
	apiAuthEnabled = false
}

func callAPI(c cloudAPI) ([]byte, error) { return c.Request("", "", "", nil) }

func TestSessionStoreExpiredNoRetry(t *testing.T) {
	var requests atomic.Int32
	refreshes := useFakeCloudsOpts(t, errors.New("xiaomi: passToken expired"), false, &requests)

	s := newSessionStore(filepath.Join(t.TempDir(), "xiaomi_session.json"))
	s.accounts["1"] = testSession("1", "old")

	for range 5 {
		if _, err := s.request("1", callAPI); err == nil {
			t.Fatal("request() succeeded unexpectedly")
		}
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("refreshes = %d, want 1", got)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1 (expired account must not call the cloud)", got)
	}

	// new QR login clears expired
	if _, err := s.upsert(&fakeCloud{sess: *testSession("1", "a")}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.request("1", callAPI); err != nil || string(res) != "ok" {
		t.Fatalf("request() after re-login = %s, %v", res, err)
	}
}

func TestSessionStoreRefreshInterval(t *testing.T) {
	refreshes := useFakeCloudsOpts(t, nil, true, nil)

	s := newSessionStore(filepath.Join(t.TempDir(), "xiaomi_session.json"))
	s.accounts["1"] = testSession("1", "a")

	for range 5 {
		if _, err := s.request("1", callAPI); err == nil {
			t.Fatal("request() succeeded unexpectedly")
		}
	}
	if got := refreshes.Load(); got != 1 {
		t.Fatalf("refreshes = %d, want 1 within refreshInterval", got)
	}

	orig := refreshInterval
	refreshInterval = 0
	defer func() { refreshInterval = orig }()

	_, _ = s.request("1", callAPI)
	if got := refreshes.Load(); got != 2 {
		t.Fatalf("refreshes = %d, want 2 after interval", got)
	}
}

func TestSessionStoreRefreshNetworkError(t *testing.T) {
	netErr := &url.Error{Op: "Get", URL: "https://account.xiaomi.com", Err: errors.New("dial tcp: timeout")}
	useFakeClouds(t, netErr)

	s := newSessionStore(filepath.Join(t.TempDir(), "xiaomi_session.json"))
	s.accounts["1"] = testSession("1", "old")

	if _, err := s.request("1", callAPI); !errors.Is(err, netErr) {
		t.Fatalf("request() error = %v, want network error", err)
	}
	if list := s.list(); list[0].Expired {
		t.Fatal("network error must not mark the account expired")
	}
}

func TestSetQRStatusReplaced(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	setQRStatus(ctx, "pending", "", "")
	cancel()

	setQRStatus(ctx, "ok", "1", "")
	if qr.status != "pending" {
		t.Fatalf("status = %q, replaced login must not change it", qr.status)
	}

	setQRStatus(context.Background(), "error", "", "boom")
	if qr.status != "error" || qr.err != "boom" {
		t.Fatalf("status = %q, err = %q", qr.status, qr.err)
	}
}
