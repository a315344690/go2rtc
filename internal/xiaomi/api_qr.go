package xiaomi

// Fork-only: QR login and account management API.

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"

	"github.com/AlexxIT/go2rtc/internal/api"
	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/pkg/xiaomi"
)

// apiAuthEnabled is true when go2rtc API basic auth is configured.
// In that case api.middlewareAuth already verified remote callers.
var apiAuthEnabled bool

func initAPIGate() {
	var v struct {
		Mod struct {
			Username string `yaml:"username"`
		} `yaml:"api"`
	}
	app.LoadConfig(&v)
	apiAuthEnabled = v.Mod.Username != ""
}

func isLoopback(remoteAddr string) bool {
	return strings.HasPrefix(remoteAddr, "127.") || strings.HasPrefix(remoteAddr, "[::1]") || remoteAddr == "@"
}

// apiGate rejects remote callers when the API has no auth: the Xiaomi API can
// bind/remove cloud accounts and list devices, so it fails closed.
func apiGate(w http.ResponseWriter, r *http.Request) bool {
	if apiAuthEnabled || isLoopback(r.RemoteAddr) {
		return true
	}
	http.Error(w, "xiaomi: remote access requires api.username/password in config", http.StatusForbidden)
	return false
}

var qr struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	status string // pending, ok, expired, error
	userID string
	err    string
}

// apiQRGet handles GET requests that are not the upstream device list.
func apiQRGet(w http.ResponseWriter, r *http.Request) bool {
	query := r.URL.Query()

	if query.Has("login") {
		qr.mu.Lock()
		res := map[string]string{"status": qr.status, "id": qr.userID, "error": qr.err}
		qr.mu.Unlock()
		api.ResponseJSON(w, res)
		return true
	}

	if query.Get("id") == "" {
		if store == nil {
			api.ResponseJSON(w, []accountInfo{})
		} else {
			api.ResponseJSON(w, store.list())
		}
		return true
	}

	return false
}

func apiQRStart(w http.ResponseWriter, r *http.Request) {
	if store == nil {
		http.Error(w, "xiaomi: session store not initialized", http.StatusInternalServerError)
		return
	}

	qr.mu.Lock()
	if qr.cancel != nil {
		qr.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), xiaomi.QRLoginTTL)
	qr.cancel = cancel
	qr.status, qr.userID, qr.err = "pending", "", ""
	qr.mu.Unlock()

	login, err := xiaomi.StartQRLogin(ctx, AppXiaomiHome)
	if err != nil {
		setQRStatus(ctx, "error", "", err.Error())
		cancel()
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	go func() {
		defer cancel()

		cloud, err := login.Wait(ctx)
		switch {
		case err == xiaomi.ErrQRExpired:
			setQRStatus(ctx, "expired", "", err.Error())
			return
		case err != nil:
			setQRStatus(ctx, "error", "", err.Error())
			return
		}

		userID, err := store.upsert(cloud)
		if err != nil {
			log.Error().Err(err).Msg("[xiaomi] save sessions")
			setQRStatus(ctx, "error", userID, err.Error())
			return
		}

		log.Info().Str("user", userID).Msg("[xiaomi] QR login ok")
		setQRStatus(ctx, "ok", userID, "")
	}()

	api.ResponseJSON(w, map[string]any{
		"qr":         base64.StdEncoding.EncodeToString(login.QRPNG),
		"expires_in": int(xiaomi.QRLoginTTL.Seconds()),
	})
}

// setQRStatus ignores updates from a login that was replaced by a newer one
// (its ctx is cancelled by the next apiQRStart)
func setQRStatus(ctx context.Context, status, userID, errMsg string) {
	qr.mu.Lock()
	defer qr.mu.Unlock()
	if ctx.Err() == context.Canceled {
		return
	}
	qr.status, qr.userID, qr.err = status, userID, errMsg
}

func apiAccountDelete(w http.ResponseWriter, r *http.Request) {
	userID := r.URL.Query().Get("id")
	if userID == "" || store == nil {
		http.Error(w, "wrong request", http.StatusBadRequest)
		return
	}
	if err := store.remove(userID); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	log.Info().Str("user", userID).Msg("[xiaomi] account removed")
}
