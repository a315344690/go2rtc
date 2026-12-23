package xiaomi

// Fork-only: persistent Xiaomi cloud sessions with on-demand refresh.
// Kept out of xiaomi.go so upstream changes merge without conflicts.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/app"
	"github.com/AlexxIT/go2rtc/pkg/xiaomi"
)

const sessionFileVersion = 1

type sessionFile struct {
	Version  int                        `json:"version"`
	Accounts map[string]*xiaomi.Session `json:"accounts"`
}

type sessionStore struct {
	path string

	mu       sync.Mutex
	accounts map[string]*xiaomi.Session
	clouds   map[string]cloudAPI
	expired  map[string]bool
	refresh  map[string]*sync.Mutex
	// last refresh attempt, limits refresh rate on repeated auth errors
	lastRefresh map[string]time.Time
}

type accountInfo struct {
	ID      string `json:"id"`
	Expired bool   `json:"expired"`
}

var store *sessionStore

var errNoSession = errors.New("xiaomi: no session, scan QR code in web UI")

func initSessionStore(cfg map[string]string) {
	path := cfg["session_file"]
	if path == "" {
		path = defaultSessionPath()
	}

	for key := range cfg {
		if key != "session_file" {
			log.Warn().Str("user", key).Msg("[xiaomi] legacy token in config is ignored, scan QR code in web UI")
		}
	}

	store = newSessionStore(path)
	if err := store.load(); err != nil {
		log.Error().Err(err).Str("path", path).Msg("[xiaomi] load sessions")
	}
}

func defaultSessionPath() string {
	if app.ConfigPath != "" {
		return filepath.Join(filepath.Dir(app.ConfigPath), "xiaomi_session.json")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "go2rtc", "xiaomi_session.json")
	}
	return "xiaomi_session.json"
}

func newSessionStore(path string) *sessionStore {
	return &sessionStore{
		path:     path,
		accounts: map[string]*xiaomi.Session{},
		clouds:   map[string]cloudAPI{},
		expired:  map[string]bool{},
		refresh:  map[string]*sync.Mutex{},

		lastRefresh: map[string]time.Time{},
	}
}

func (s *sessionStore) load() error {
	b, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	var f sessionFile
	if err = json.Unmarshal(b, &f); err != nil {
		return err
	}
	if f.Version != sessionFileVersion {
		return fmt.Errorf("xiaomi: unsupported session file version: %d", f.Version)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range f.Accounts {
		if sess != nil {
			s.accounts[id] = sess
		}
	}
	return nil
}

// save must be called with s.mu locked
func (s *sessionStore) save() error {
	b, err := json.MarshalIndent(sessionFile{Version: sessionFileVersion, Accounts: s.accounts}, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(s.path)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".xiaomi_session-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after successful rename

	if err = tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(b); err == nil {
			err = tmp.Sync()
		}
	}
	if err1 := tmp.Close(); err == nil {
		err = err1
	}
	if err != nil {
		return err
	}

	return os.Rename(tmp.Name(), s.path)
}

func (s *sessionStore) upsert(cloud cloudAPI) (string, error) {
	sess := cloud.Session()
	if sess == nil {
		return "", errors.New("xiaomi: cloud is not logged in")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.accounts[sess.UserID] = sess
	s.clouds[sess.UserID] = cloud
	delete(s.expired, sess.UserID)
	delete(s.lastRefresh, sess.UserID)
	return sess.UserID, s.save()
}

func (s *sessionStore) remove(userID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.accounts[userID]; !ok {
		return nil
	}
	delete(s.accounts, userID)
	delete(s.clouds, userID)
	delete(s.expired, userID)
	delete(s.lastRefresh, userID)
	return s.save()
}

func (s *sessionStore) list() []accountInfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := make([]accountInfo, 0, len(s.accounts))
	for id := range s.accounts {
		items = append(items, accountInfo{ID: id, Expired: s.expired[id]})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items
}

// cloud returns a cached Cloud without any network request
func (s *sessionStore) cloud(userID string) (cloudAPI, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if cloud := s.clouds[userID]; cloud != nil {
		return cloud, nil
	}
	sess := s.accounts[userID]
	if sess == nil {
		return nil, errNoSession
	}
	cloud := newCloudFromSession(sess)
	s.clouds[userID] = cloud
	return cloud, nil
}

func (s *sessionStore) refreshLock(userID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()

	mu := s.refresh[userID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.refresh[userID] = mu
	}
	return mu
}

// newCloudFromSession can be replaced in tests
var newCloudFromSession = func(sess *xiaomi.Session) cloudAPI {
	return xiaomi.NewCloudFromSession(AppXiaomiHome, sess)
}

type cloudAPI interface {
	Request(baseURL, apiURL, params string, headers map[string]string) ([]byte, error)
	Refresh() error
	Session() *xiaomi.Session
}

// refreshInterval is a var for tests
var refreshInterval = time.Minute

func expiredError(userID string) error {
	return fmt.Errorf("xiaomi: session expired for %s, re-scan QR code in web UI", userID)
}

// request calls the cloud API and refreshes the session once on auth error.
// Expired accounts and repeated auth errors do not hit the login server again.
func (s *sessionStore) request(userID string, call func(cloudAPI) ([]byte, error)) ([]byte, error) {
	s.mu.Lock()
	expired := s.expired[userID]
	s.mu.Unlock()

	if expired {
		return nil, expiredError(userID)
	}

	cloud, err := s.cloud(userID)
	if err != nil {
		return nil, err
	}

	res, err := call(cloud)
	if !xiaomi.IsAuthError(err) {
		return res, err
	}

	mu := s.refreshLock(userID)
	mu.Lock()
	defer mu.Unlock()

	s.mu.Lock()
	current := s.clouds[userID]
	sess := s.accounts[userID]
	expired = s.expired[userID]
	last := s.lastRefresh[userID]
	s.mu.Unlock()

	switch {
	case sess == nil:
		return nil, errNoSession
	case expired: // marked by another request while we were waiting
		return nil, expiredError(userID)
	case current != nil && current != cloud: // refreshed by another request
		return call(current)
	case time.Since(last) < refreshInterval:
		return nil, err
	}

	s.mu.Lock()
	s.lastRefresh[userID] = time.Now()
	s.mu.Unlock()

	fresh := newCloudFromSession(sess)
	if err = fresh.Refresh(); err != nil {
		// network problem, the session may still be valid
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			log.Warn().Err(err).Str("user", userID).Msg("[xiaomi] session refresh failed, will retry later")
			return nil, err
		}

		log.Warn().Err(err).Str("user", userID).Msg("[xiaomi] session refresh failed")

		s.mu.Lock()
		s.expired[userID] = true
		s.mu.Unlock()

		return nil, expiredError(userID)
	}

	log.Debug().Str("user", userID).Msg("[xiaomi] session refreshed")

	if newSess := fresh.Session(); newSess != nil {
		s.mu.Lock()
		s.accounts[userID] = newSess
		s.clouds[userID] = fresh
		delete(s.expired, userID)
		if err = s.save(); err != nil {
			log.Error().Err(err).Msg("[xiaomi] save sessions")
		}
		s.mu.Unlock()
	}

	return call(fresh)
}

// cloudRequestWithRefresh replaces upstream cloudRequest
func cloudRequestWithRefresh(userID, region, apiURL, params string) ([]byte, error) {
	if store == nil {
		return nil, errNoSession
	}
	return store.request(userID, func(c cloudAPI) ([]byte, error) {
		return c.Request(GetBaseURL(region), apiURL, params, nil)
	})
}
