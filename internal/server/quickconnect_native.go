package server

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

const nativeQCTTL = 10 * time.Minute

type nativeQCEntry struct {
	Secret        string
	Code          string
	DeviceID      string
	DeviceName    string
	AppName       string
	AppVersion    string
	DateAdded     time.Time
	Authenticated bool
	UserID        int64
}

func (e *nativeQCEntry) toJSON() map[string]any {
	return map[string]any{
		"Authenticated": e.Authenticated,
		"Secret":        e.Secret,
		"Code":          e.Code,
		"DeviceId":      e.DeviceID,
		"DeviceName":    e.DeviceName,
		"AppName":       e.AppName,
		"AppVersion":    e.AppVersion,
		"DateAdded":     e.DateAdded.UTC().Format(time.RFC3339),
	}
}

// nativeQuickConnect holds short-lived Quick Connect login codes for Jellyfin TV/mobile
// clients (Wholphin, Swiftfin, Android TV) signing in against Pocket Watch's /jellyfin gateway.
type nativeQuickConnect struct {
	mu       sync.Mutex
	bySecret map[string]*nativeQCEntry
	byCode   map[string]*nativeQCEntry
}

var reMediaBrowserParam = regexp.MustCompile(`(?i)\b(Client|Device|DeviceId|Version)=(?:"([^"]*)"|([^,\s"]+))`)

func parseMediaBrowserHeader(r *http.Request) (appName, deviceName, deviceID, appVersion string) {
	hdr := firstNonEmpty(r.Header.Get("X-Emby-Authorization"), r.Header.Get("Authorization"))
	for _, m := range reMediaBrowserParam.FindAllStringSubmatch(hdr, -1) {
		val := m[2] + m[3]
		switch strings.ToLower(m[1]) {
		case "client":
			appName = val
		case "device":
			deviceName = val
		case "deviceid":
			deviceID = val
		case "version":
			appVersion = val
		}
	}
	return
}

func randomSixDigitCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	}
	return fmt.Sprintf("%06d", n.Int64())
}

func normalizeQCCode(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (q *nativeQuickConnect) pruneLocked() {
	now := time.Now()
	for sec, e := range q.bySecret {
		if now.Sub(e.DateAdded) > nativeQCTTL {
			delete(q.bySecret, sec)
			delete(q.byCode, e.Code)
		}
	}
	for code, e := range q.byCode {
		if now.Sub(e.DateAdded) > nativeQCTTL {
			delete(q.byCode, code)
		}
	}
}

func (q *nativeQuickConnect) initiate(r *http.Request) *nativeQCEntry {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.bySecret == nil {
		q.bySecret = map[string]*nativeQCEntry{}
		q.byCode = map[string]*nativeQCEntry{}
	}
	q.pruneLocked()
	app, dev, devID, ver := parseMediaBrowserHeader(r)
	code := randomSixDigitCode()
	for i := 0; i < 16; i++ {
		if _, exists := q.byCode[code]; !exists {
			break
		}
		code = randomSixDigitCode()
	}
	e := &nativeQCEntry{
		Secret:     store.RandomToken(16),
		Code:       code,
		DeviceID:   firstNonEmpty(devID, store.RandomToken(8)),
		DeviceName: firstNonEmpty(dev, "TV / Jellyfin app"),
		AppName:    firstNonEmpty(app, "Jellyfin Client"),
		AppVersion: firstNonEmpty(ver, "1.0"),
		DateAdded:  time.Now().UTC(),
	}
	q.bySecret[e.Secret] = e
	q.byCode[e.Code] = e
	cp := *e
	return &cp
}

func (q *nativeQuickConnect) state(secret string) (*nativeQCEntry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneLocked()
	e, ok := q.bySecret[strings.TrimSpace(secret)]
	if !ok {
		return nil, false
	}
	cp := *e
	return &cp, true
}

func (q *nativeQuickConnect) authorize(rawCode string, uid int64) (*nativeQCEntry, bool) {
	code := normalizeQCCode(rawCode)
	if len(code) != 6 {
		return nil, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneLocked()
	e, ok := q.byCode[code]
	if !ok {
		return nil, false
	}
	e.Authenticated = true
	e.UserID = uid
	delete(q.byCode, code) // each code can only be authorized once
	cp := *e
	return &cp, true
}

func (q *nativeQuickConnect) consume(secret string) (*nativeQCEntry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pruneLocked()
	sec := strings.TrimSpace(secret)
	e, ok := q.bySecret[sec]
	if !ok || !e.Authenticated || e.UserID <= 0 {
		return nil, false
	}
	delete(q.bySecret, sec)
	delete(q.byCode, e.Code)
	cp := *e
	return &cp, true
}

// handleNativeQuickConnectAuthorize lets a signed-in Pocket Watch user (including
// Pocket Core SSO users with no local password) approve a 6-digit Quick Connect
// code shown on Wholphin or another Jellyfin TV app.
func (s *Server) handleNativeQuickConnectAuthorize(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := decode(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	u := userFrom(r.Context())
	entry, ok := s.nativeQC.authorize(in.Code, u.ID)
	if !ok {
		writeErr(w, http.StatusNotFound, "Code not found or expired — ask your TV app for a new code.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"app_name":    entry.AppName,
		"device_name": entry.DeviceName,
	})
}
