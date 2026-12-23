package xiaomi

// Fork-only: QR code login via account.xiaomi.com/longPolling, ported from
// mihome-mac core/src/auth.rs. Avoids password login and its captcha/2FA steps.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
)

const (
	QRLoginTTL      = 5 * time.Minute
	qrLoginEndpoint = "https://" + accountHost
)

// qrPollTimeout is a var for tests
var qrPollTimeout = 25 * time.Second

var ErrQRExpired = errors.New("xiaomi: QR code expired")

// qrBaseTransport is replaced in tests.
var qrBaseTransport http.RoundTripper

type QRLogin struct {
	LoginURL string // QR code content
	QRPNG    []byte

	cloud   *Cloud
	lp      string
	created time.Time
}

// StartQRLogin requests a new login QR code. Call Wait to get the logged-in Cloud.
func StartQRLogin(ctx context.Context, sid string) (*QRLogin, error) {
	jar, _ := cookiejar.New(nil)

	transport := newSessionTransport()
	transport.base = qrBaseTransport

	c := NewCloud(sid)
	c.client.Jar = jar
	c.client.Transport = transport

	// 1. serviceLogin gives the location with login params
	rawURL := qrLoginEndpoint + "/pass/serviceLogin?_json=true&sid=" + url.QueryEscape(sid) + "&_locale=" + loginLocale
	var v1 struct {
		Location string `json:"location"`
	}
	if err := c.getJSON(ctx, rawURL, &v1); err != nil {
		return nil, err
	}
	if v1.Location == "" {
		return nil, errors.New("xiaomi: serviceLogin has no location")
	}

	location, err := url.Parse(v1.Location)
	if err != nil {
		return nil, err
	}

	query := location.Query()
	query.Set("theme", "")
	query.Set("bizDeviceType", "")
	query.Set("_hasLogo", "false")
	query.Set("_qrsize", "240")
	query.Set("_dc", strconv.FormatInt(time.Now().UnixMilli(), 10))

	// 2. loginUrl gives the QR content and the long polling URL
	var v2 struct {
		Code     int    `json:"code"`
		LoginURL string `json:"loginUrl"`
		LP       string `json:"lp"`
	}
	if err = c.getJSON(ctx, qrLoginEndpoint+"/longPolling/loginUrl?"+query.Encode(), &v2); err != nil {
		return nil, err
	}
	if v2.Code != 0 || v2.LoginURL == "" || v2.LP == "" {
		return nil, fmt.Errorf("xiaomi: get QR code failed, code=%d", v2.Code)
	}

	png, err := qrcode.Encode(v2.LoginURL, qrcode.Medium, 240)
	if err != nil {
		return nil, err
	}

	return &QRLogin{
		LoginURL: v2.LoginURL,
		QRPNG:    png,
		cloud:    c,
		lp:       v2.LP,
		created:  time.Now(),
	}, nil
}

// Wait blocks until the QR code is scanned and confirmed in the Mi Home app,
// the QR code expires or ctx is cancelled.
func (q *QRLogin) Wait(ctx context.Context) (*Cloud, error) {
	ctx, cancel := context.WithDeadline(ctx, q.created.Add(QRLoginTTL))
	defer cancel()

	var failures int

	for {
		data, err := q.poll(ctx)

		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ErrQRExpired
			}
			return nil, ctx.Err()
		}

		var fatal *qrFatalError
		switch {
		case errors.As(err, &fatal):
			return nil, err
		case err != nil:
			// temporary error: network, bad status, bad body
			sleepCtx(ctx, retryDelay(failures)) // ctx is checked on next iteration
			failures++
			continue
		}

		failures = 0

		if data == nil {
			continue // not scanned yet
		}

		return q.finish(data)
	}
}

type qrResult struct {
	Code      int             `json:"code"`
	Location  string          `json:"location"`
	Ssecurity []byte          `json:"ssecurity"`
	PassToken string          `json:"passToken"`
	UserID    json.RawMessage `json:"userId"`
	CUserID   json.RawMessage `json:"cUserId"`
}

type qrFatalError struct{ msg string }

func (e *qrFatalError) Error() string { return e.msg }

// poll does one long polling request. Returns nil data if not confirmed yet.
func (q *QRLogin) poll(ctx context.Context) (*qrResult, error) {
	ctx, cancel := context.WithTimeout(ctx, qrPollTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", q.lp, nil)
	if err != nil {
		return nil, &qrFatalError{err.Error()}
	}

	// own client without the 15s timeout of the cloud client
	client := &http.Client{Jar: q.cloud.client.Jar, Transport: q.cloud.client.Transport}

	res, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, nil // quiet long poll, nobody scanned yet
		}
		return nil, err
	}
	defer res.Body.Close()

	switch {
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		return nil, &qrFatalError{"xiaomi: long polling rejected: " + res.Status}
	case res.StatusCode != http.StatusOK:
		return nil, errors.New("xiaomi: long polling: " + res.Status)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	var v qrResult
	if err = json.Unmarshal(bytes.TrimPrefix(body, []byte("&&&START&&&")), &v); err != nil {
		return nil, err
	}

	if v.Code != 0 || v.Location == "" {
		return nil, nil
	}

	return &v, nil
}

func (q *QRLogin) finish(v *qrResult) (*Cloud, error) {
	c := q.cloud

	c.userID = string(bytes.Trim(v.UserID, `"`))
	c.passToken = v.PassToken
	c.ssecurity = v.Ssecurity

	// collect serviceToken (and passToken if missing) from the callback redirects
	err := c.finishAuth(v.Location, true)

	// same fallback as LoginWithVerify
	if errors.Is(err, errMissingServiceToken) {
		err = c.Refresh()
	}
	if err != nil {
		return nil, err
	}

	// same fallback as mihome-mac: cUserId from JSON if no cookie
	if cUserID := string(bytes.Trim(v.CUserID, `"`)); cUserID != "" && cUserID != "null" && strings.Contains(c.cookies, "cUserId=;") {
		c.cookies = strings.Replace(c.cookies, "cUserId=;", "cUserId="+cUserID+";", 1)
	}

	c.client.Jar = nil // the session lives in c.cookies from now on
	return c, nil
}

func (c *Cloud) getJSON(ctx context.Context, rawURL string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return err
	}
	res, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return errors.New("xiaomi: " + res.Status)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(bytes.TrimPrefix(body, []byte("&&&START&&&")), v)
}

func retryDelay(failures int) time.Duration {
	delays := []time.Duration{1, 2, 4, 8, 15}
	return delays[min(failures, len(delays)-1)] * time.Second
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
