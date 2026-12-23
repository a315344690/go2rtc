package xiaomi

// Fork-only: session export/import for QR login. Kept in a separate file so
// upstream changes to cloud.go merge without conflicts.

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Session is everything needed to call the Xiaomi cloud API without logging in
// again, plus the device identity used to refresh it with passToken.
type Session struct {
	UserID       string    `json:"user_id"`
	CUserID      string    `json:"c_user_id"`
	ServiceToken string    `json:"service_token"`
	Ssecurity    []byte    `json:"ssecurity"`
	PassToken    string    `json:"pass_token"`
	DeviceID     string    `json:"device_id"`
	PassO        string    `json:"pass_o"`
	UA           string    `json:"ua"`
	UpdatedAt    time.Time `json:"updated_at"`
}

const accountHost = "account.xiaomi.com"
const loginLocale = "zh_CN"

// NewCloudFromSession restores a logged-in Cloud. It does not make any request.
func NewCloudFromSession(sid string, s *Session) *Cloud {
	c := NewCloud(sid)
	c.client.Transport = &sessionTransport{deviceID: s.DeviceID, passO: s.PassO, ua: s.UA}
	c.userID = s.UserID
	c.passToken = s.PassToken
	c.ssecurity = s.Ssecurity
	c.cookies = fmt.Sprintf("userId=%s; cUserId=%s; serviceToken=%s", s.UserID, s.CUserID, s.ServiceToken)
	return c
}

// Session exports current credentials. Returns nil if the Cloud is not logged in.
func (c *Cloud) Session() *Session {
	if c.cookies == "" || c.userID == "" {
		return nil
	}

	s := &Session{
		UserID:    c.userID,
		Ssecurity: c.ssecurity,
		PassToken: c.passToken,
		UpdatedAt: time.Now(),
	}

	for _, part := range strings.Split(c.cookies, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch k {
		case "cUserId":
			s.CUserID = v
		case "serviceToken":
			s.ServiceToken = v
		}
	}

	if t, ok := c.client.Transport.(*sessionTransport); ok {
		s.DeviceID, s.PassO, s.UA = t.deviceID, t.passO, t.ua
	}

	return s
}

// Refresh gets a new serviceToken with the stored passToken, keeping the same
// deviceId and User-Agent. On error the Cloud must be discarded.
func (c *Cloud) Refresh() error {
	if c.userID == "" || c.passToken == "" {
		return errors.New("xiaomi: no passToken for refresh")
	}
	return c.LoginWithToken(c.userID, c.passToken)
}

// IsAuthError reports whether err means the serviceToken/ssecurity is no
// longer accepted by the cloud API.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.HasPrefix(s, "401") || strings.HasPrefix(s, "403") {
		return true
	}
	if !strings.HasPrefix(s, "xiaomi: ") {
		return false
	}
	for _, word := range []string{"auth", "token", "login", "sign"} {
		if strings.Contains(s, word) {
			return true
		}
	}
	return false
}

// sessionTransport sets the persistent device identity on every request.
type sessionTransport struct {
	base     http.RoundTripper
	deviceID string
	passO    string
	ua       string
}

func newSessionTransport() *sessionTransport {
	passO := randString(16)
	return &sessionTransport{
		deviceID: randString(16),
		passO:    passO,
		ua:       makeUA(passO),
	}
}

func (t *sessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())

	if t.ua != "" {
		req.Header.Set("User-Agent", t.ua)
	}

	if req.URL.Host == accountHost && t.deviceID != "" {
		cookie := req.Header.Get("Cookie")
		if !strings.Contains(cookie, "deviceId=") {
			extra := "deviceId=" + t.deviceID + "; pass_o=" + t.passO + "; uLocale=" + loginLocale
			if cookie != "" {
				cookie += "; " + extra
			} else {
				cookie = extra
			}
			req.Header.Set("Cookie", cookie)
		}
	}

	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

const randChars = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-"

func randString(n int) string {
	return randFrom(randChars, n)
}

func randFrom(chars string, n int) string {
	b := make([]byte, n)
	max := big.NewInt(int64(len(chars)))
	for i := range b {
		j, _ := rand.Int(rand.Reader, max)
		b[i] = chars[j.Int64()]
	}
	return string(b)
}

// makeUA mimics the Mi Home Android app, same as mihome-mac.
func makeUA(passO string) string {
	const hex = "0123456789ABCDEF"
	return fmt.Sprintf(
		"Android-15-11.0.701-Xiaomi-23046RP50C-OS2.0.212.0.VMYCNXM-%s-CN-%s-%s-SmartHome-MI_APP_STORE-%s|%s|%s-64",
		randFrom(hex, 40), randFrom(hex, 32), randFrom(hex, 32), randFrom(hex, 40), randFrom(hex, 40), passO,
	)
}
