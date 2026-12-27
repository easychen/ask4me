package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base32"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	serverchan_sdk "github.com/easychen/serverchan-sdk-golang"
	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)

//go:embed ui/dist/*
var uiDistEmbedFS embed.FS

var uiAssetVersion = computeUIAssetVersion()

func computeUIAssetVersion() string {
	h := sha256.New()
	names := []string{"ui/dist/e2ee.bundle.js", "ui/dist/jsonforms.bundle.js", "ui/dist/markdown.bundle.js"}
	for _, name := range names {
		if b, err := uiDistEmbedFS.ReadFile(name); err == nil {
			_, _ = h.Write([]byte(name))
			_, _ = h.Write(b)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:10]
}

type Config struct {
	BaseURL                     string          `yaml:"base_url"`
	APIKey                      string          `yaml:"api_key"`
	ServerChanSendKey           string          `yaml:"serverchan_sendkey"`
	AppriseURLs                 []string        `yaml:"apprise_urls"`
	AppriseBin                  string          `yaml:"apprise_bin"`
	SQLitePath                  string          `yaml:"sqlite_path"`
	DefaultExpiresInSeconds     int             `yaml:"default_expires_in_seconds"`
	SSEHeartbeatIntervalSeconds int             `yaml:"sse_heartbeat_interval_seconds"`
	ListenAddr                  string          `yaml:"listen_addr"`
	TerminalCacheSeconds        int             `yaml:"terminal_cache_seconds"`
	MultiUser                   MultiUserConfig `yaml:"multi_user"`
	E2EE                        E2EEConfig      `yaml:"e2ee"`
}

func (c *Config) normalize() error {
	if strings.TrimSpace(c.BaseURL) == "" {
		return errors.New("base_url is required")
	}
	_, err := url.Parse(c.BaseURL)
	if err != nil {
		return fmt.Errorf("invalid base_url: %w", err)
	}
	if err := c.MultiUser.normalize(); err != nil {
		return err
	}
	if err := c.E2EE.normalize(c.BaseURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.APIKey) == "" && !c.MultiUser.Enabled {
		return errors.New("api_key is required")
	}
	if c.MultiUser.Enabled && c.MultiUser.Auth.Mode == multiUserModeAllowlist &&
		len(c.MultiUser.Auth.Keys) == 0 {
		return errors.New("multi_user.auth.keys is required when multi_user.auth.mode=allowlist (api_key is ignored in multi-user mode)")
	}
	if strings.TrimSpace(c.SQLitePath) == "" {
		c.SQLitePath = "./ask4me.db"
	}
	if strings.TrimSpace(c.AppriseBin) == "" {
		c.AppriseBin = "apprise"
	}
	if c.DefaultExpiresInSeconds <= 0 {
		c.DefaultExpiresInSeconds = 3600
	}
	if c.SSEHeartbeatIntervalSeconds <= 0 {
		c.SSEHeartbeatIntervalSeconds = 15
	}
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = ":8080"
	}
	if c.TerminalCacheSeconds <= 0 {
		c.TerminalCacheSeconds = 60
	}
	return nil
}

type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Time      string          `json:"time"`
	RequestID string          `json:"request_id"`
	Data      json.RawMessage `json:"data"`
}

type runtimeHub struct {
	mu          sync.Mutex
	subscribers map[string]map[chan Event]struct{}
	terminal    map[string]terminalCacheEntry
	ttl         time.Duration
}

type terminalCacheEntry struct {
	event   Event
	expires time.Time
}

func newRuntimeHub(ttl time.Duration) *runtimeHub {
	h := &runtimeHub{
		subscribers: map[string]map[chan Event]struct{}{},
		terminal:    map[string]terminalCacheEntry{},
		ttl:         ttl,
	}
	go h.evictLoop()
	return h
}

func (h *runtimeHub) evictLoop() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for range t.C {
		now := time.Now()
		h.mu.Lock()
		for k, v := range h.terminal {
			if now.After(v.expires) {
				delete(h.terminal, k)
			}
		}
		h.mu.Unlock()
	}
}

func (h *runtimeHub) subscribe(requestID string) (chan Event, func()) {
	ch := make(chan Event, 16)
	h.mu.Lock()
	m := h.subscribers[requestID]
	if m == nil {
		m = map[chan Event]struct{}{}
		h.subscribers[requestID] = m
	}
	m[ch] = struct{}{}
	h.mu.Unlock()

	unsub := func() {
		h.mu.Lock()
		if m := h.subscribers[requestID]; m != nil {
			delete(m, ch)
			if len(m) == 0 {
				delete(h.subscribers, requestID)
			}
		}
		h.mu.Unlock()
		close(ch)
	}
	return ch, unsub
}

func (h *runtimeHub) publish(ev Event) {
	h.mu.Lock()
	m := h.subscribers[ev.RequestID]
	for ch := range m {
		select {
		case ch <- ev:
		default:
		}
	}
	h.mu.Unlock()
}

func (h *runtimeHub) setTerminal(ev Event) {
	h.mu.Lock()
	h.terminal[ev.RequestID] = terminalCacheEntry{
		event:   ev,
		expires: time.Now().Add(h.ttl),
	}
	delete(h.subscribers, ev.RequestID)
	h.mu.Unlock()
}

func (h *runtimeHub) getTerminal(requestID string) (Event, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.terminal[requestID]
	if !ok {
		return Event{}, false
	}
	if time.Now().After(v.expires) {
		delete(h.terminal, requestID)
		return Event{}, false
	}
	return v.event, true
}

type store struct {
	db *sql.DB
}

func newStore(db *sql.DB) (*store, error) {
	s := &store{db: db}
	stmts := []string{
		`PRAGMA journal_mode=WAL;`,
		`CREATE TABLE IF NOT EXISTS requests (
			request_id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			body TEXT NOT NULL,
			mcd TEXT NOT NULL,
			status TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS tokens (
			request_id TEXT NOT NULL,
			token_hash TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			used_at INTEGER,
			PRIMARY KEY(request_id, token_hash)
		);`,
		`CREATE TABLE IF NOT EXISTS answers (
			request_id TEXT PRIMARY KEY,
			action TEXT,
			text TEXT,
			payload_json TEXT,
			created_at INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS events (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			request_id TEXT NOT NULL,
			event_id TEXT NOT NULL,
			type TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_events_request_seq ON events(request_id, seq);`,
	}
	for _, st := range stmts {
		if _, err := db.Exec(st); err != nil {
			return nil, err
		}
	}
	if err := ensureTableColumns(db, "requests", map[string]string{
		"jsonforms_schema_json":   "TEXT",
		"jsonforms_uischema_json": "TEXT",
		"jsonforms_data_json":     "TEXT",
		"jsonforms_submit_label":  "TEXT",
		"jsonforms_renderer":      "TEXT",
		"api_key_hash":            "TEXT",
		"client_ip":               "TEXT",
		"e2ee_enabled":            "INTEGER NOT NULL DEFAULT 0",
		"e2ee_salt":               "TEXT",
		"e2ee_iterations":         "INTEGER NOT NULL DEFAULT 0",
		"e2ee_answers":            "INTEGER NOT NULL DEFAULT 0",
	}); err != nil {
		return nil, err
	}
	if err := ensureTableColumns(db, "answers", map[string]string{
		"payload_json": "TEXT",
	}); err != nil {
		return nil, err
	}
	indexStmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_requests_key_created ON requests(api_key_hash, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_requests_ip_created ON requests(client_ip, created_at);`,
		`CREATE INDEX IF NOT EXISTS idx_requests_created ON requests(created_at);`,
	}
	for _, st := range indexStmts {
		if _, err := db.Exec(st); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func ensureTableColumns(db *sql.DB, table string, columns map[string]string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	defer rows.Close()

	existing := map[string]struct{}{}
	for rows.Next() {
		var cid int
		var name string
		var ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		existing[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for name, typ := range columns {
		if _, ok := existing[name]; ok {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + name + ` ` + typ); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) createRequest(
	ctx context.Context,
	reqID, title, body, mcd, status string,
	expiresAt time.Time,
	jsonformsSchemaJSON, jsonformsUISchemaJSON, jsonformsDataJSON, jsonformsSubmitLabel, jsonformsRenderer sql.NullString,
	apiKeyHash, clientIP string,
	e2eeEnabled bool, e2eeSalt string, e2eeIterations int, e2eeAnswers bool,
) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO requests(
			request_id,title,body,mcd,status,expires_at,created_at,updated_at,
			jsonforms_schema_json,jsonforms_uischema_json,jsonforms_data_json,jsonforms_submit_label,jsonforms_renderer,
			api_key_hash,client_ip,
			e2ee_enabled,e2ee_salt,e2ee_iterations,e2ee_answers
		) VALUES(?,?,?,?,?,?,?, ?,?,?,?,?,?, ?,?, ?,?,?,?)`,
		reqID, title, body, mcd, status, expiresAt.Unix(), now, now,
		jsonformsSchemaJSON, jsonformsUISchemaJSON, jsonformsDataJSON, jsonformsSubmitLabel, jsonformsRenderer,
		nullIfEmpty(apiKeyHash), nullIfEmpty(clientIP),
		boolToInt(e2eeEnabled), nullIfEmpty(e2eeSalt), e2eeIterations, boolToInt(e2eeAnswers),
	)
	return err
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *store) updateRequestStatus(ctx context.Context, reqID, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET status=?, updated_at=? WHERE request_id=?`, status, time.Now().Unix(), reqID)
	return err
}

func (s *store) getRequestStatus(ctx context.Context, reqID string) (string, int64, error) {
	var status string
	var expiresAt int64
	err := s.db.QueryRowContext(ctx, `SELECT status, expires_at FROM requests WHERE request_id=?`, reqID).Scan(&status, &expiresAt)
	return status, expiresAt, err
}

func (s *store) insertToken(ctx context.Context, reqID, tokenHash string, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens(request_id,token_hash,expires_at,created_at) VALUES(?,?,?,?)`,
		reqID, tokenHash, expiresAt.Unix(), time.Now().Unix(),
	)
	return err
}

func (s *store) markTokenUsed(ctx context.Context, reqID, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tokens SET used_at=? WHERE request_id=? AND token_hash=?`, time.Now().Unix(), reqID, tokenHash)
	return err
}

func (s *store) verifyToken(ctx context.Context, reqID, tokenHash string) (bool, error) {
	var expiresAt int64
	err := s.db.QueryRowContext(ctx, `SELECT expires_at FROM tokens WHERE request_id=? AND token_hash=?`, reqID, tokenHash).Scan(&expiresAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if time.Now().Unix() > expiresAt {
		return false, nil
	}
	return true, nil
}

func (s *store) insertAnswer(ctx context.Context, reqID, action, text string, payloadJSON sql.NullString) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO answers(request_id,action,text,payload_json,created_at) VALUES(?,?,?,?,?)`,
		reqID, nullIfEmpty(action), nullIfEmpty(text), payloadJSON, time.Now().Unix(),
	)
	return err
}

func nullIfEmpty(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}

func (s *store) hasAnswer(ctx context.Context, reqID string) (bool, error) {
	var x int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM answers WHERE request_id=?`, reqID).Scan(&x)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *store) insertEvent(ctx context.Context, reqID, eventID, typ string, payload []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO events(request_id,event_id,type,payload_json,created_at) VALUES(?,?,?,?,?)`,
		reqID, eventID, typ, string(payload), time.Now().Unix(),
	)
	return err
}

func (s *store) listEvents(ctx context.Context, reqID string, afterEventID string) ([]Event, error) {
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(afterEventID) == "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT event_id, type, payload_json FROM events WHERE request_id=? ORDER BY seq ASC`,
			reqID,
		)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT e.event_id, e.type, e.payload_json
			 FROM events e
			 JOIN events a ON a.request_id=e.request_id AND a.event_id=?
			 WHERE e.request_id=? AND e.seq > a.seq
			 ORDER BY e.seq ASC`,
			afterEventID, reqID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var id, typ, payload string
		if err := rows.Scan(&id, &typ, &payload); err != nil {
			return nil, err
		}
		out = append(out, Event{
			ID:        id,
			Type:      typ,
			RequestID: reqID,
			Data:      json.RawMessage(payload),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *store) getLatestEventByTypes(ctx context.Context, reqID string, types []string) (Event, bool, error) {
	if len(types) == 0 {
		return Event{}, false, nil
	}
	placeholders := make([]string, 0, len(types))
	args := make([]any, 0, 1+len(types))
	args = append(args, reqID)
	for _, t := range types {
		placeholders = append(placeholders, "?")
		args = append(args, t)
	}
	q := fmt.Sprintf(
		`SELECT event_id, type, payload_json FROM events WHERE request_id=? AND type IN (%s) ORDER BY seq DESC LIMIT 1`,
		strings.Join(placeholders, ","),
	)
	var id, typ, payload string
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&id, &typ, &payload)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Event{}, false, nil
		}
		return Event{}, false, err
	}
	return Event{
		ID:        id,
		Type:      typ,
		RequestID: reqID,
		Data:      json.RawMessage(payload),
	}, true, nil
}

type askRequest struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	MCD       string `json:"mcd"`
	JsonForms *struct {
		Schema      json.RawMessage `json:"schema"`
		UISchema    json.RawMessage `json:"uischema"`
		Data        json.RawMessage `json:"data"`
		SubmitLabel string          `json:"submit_label"`
		Renderer    string          `json:"renderer"`
	} `json:"jsonforms"`
	Notify                 *notifySpec        `json:"notify"`
	E2EE                   *e2eeSpec          `json:"e2ee"`
	ExpiresInSeconds       int                `json:"expires_in_seconds"`
	ServerChanActionLinks  bool               `json:"serverchan_action_links"`
	ServerChanActionMotion bool               `json:"serverchan_action_motion"`
	ActionMotion           []actionMotionSpec `json:"action_motion,omitempty"`
}

type buttonSpec struct {
	Label string
	Value string
	Style string
	Icon  string
	Title string
}

type inputSpec struct {
	Name   string
	Label  string
	Submit string
}

type mcdSpec struct {
	Buttons []buttonSpec
	Input   *inputSpec
}

var (
	reButtonsStart = regexp.MustCompile(`^\s*:::\s*buttons\s*$`)
	reInputStart   = regexp.MustCompile(`^\s*:::\s*input\b(.*)$`)
	reBlockEnd     = regexp.MustCompile(`^\s*:::\s*$`)
	reButtonLine   = regexp.MustCompile(`^\s*-\s*\[(.*?)\]\(([^)\s]+)\)(.*)$`)
	reAttr         = regexp.MustCompile(`(\w+)\s*=\s*"([^"]*)"`)
)

func parseMCD(mcd string) mcdSpec {
	lines := strings.Split(mcd, "\n")
	var spec mcdSpec
	inButtons := false
	for _, ln := range lines {
		if inButtons {
			if reBlockEnd.MatchString(ln) {
				inButtons = false
				continue
			}
			if m := reButtonLine.FindStringSubmatch(ln); m != nil {
				label := strings.TrimSpace(m[1])
				value := strings.TrimSpace(m[2])
				attrs := m[3]
				if label != "" && value != "" {
					btn := buttonSpec{Label: label, Value: value}
					for _, am := range reAttr.FindAllStringSubmatch(attrs, -1) {
						k := strings.ToLower(am[1])
						v := strings.TrimSpace(am[2])
						switch k {
						case "style":
							btn.Style = normalizeActionStyle(v)
						case "icon":
							btn.Icon = normalizeActionIcon(v)
						case "title":
							btn.Title = v
						}
					}
					spec.Buttons = append(spec.Buttons, btn)
				}
			}
			continue
		}

		if reButtonsStart.MatchString(ln) {
			inButtons = true
			continue
		}

		if m := reInputStart.FindStringSubmatch(ln); m != nil {
			attrs := m[1]
			in := &inputSpec{
				Name:   "text",
				Label:  "Text",
				Submit: "Send",
			}
			for _, am := range reAttr.FindAllStringSubmatch(attrs, -1) {
				k := strings.ToLower(am[1])
				v := am[2]
				switch k {
				case "name":
					if strings.TrimSpace(v) != "" {
						in.Name = v
					}
				case "label":
					if strings.TrimSpace(v) != "" {
						in.Label = v
					}
				case "submit":
					if strings.TrimSpace(v) != "" {
						in.Submit = v
					}
				}
			}
			spec.Input = in
			continue
		}
	}
	return spec
}

type htmlData struct {
	Title          string
	Body           string
	Buttons        []buttonSpec
	Input          *inputSpec
	Action         string
	Text           string
	Done           bool
	Token          string
	RequestID      string
	JsonForms      bool
	E2EE           bool
	E2EESalt       string
	E2EEIterations int
	E2EEAnswers    bool
}

var pageTpl = template.Must(template.New("page").Funcs(template.FuncMap{
	"assetVer": func() string { return uiAssetVersion },
}).Parse(`<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8"/>
  <meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover"/>
  <title>{{.Title}}</title>
  <style>
    :root {
      color-scheme: light dark;
      --brand-50: #F4F8FE;
      --brand-100: #EBF3FF;
      --brand-200: #C5DAFA;
      --brand-600: #2965CC;
      --brand-700: #2256B0;
      --brand-solid: #2965CC;
      --brand-on-solid: #FFFFFF;
      --brand-ring: rgba(41, 101, 204, 0.22);
      --success-fg: #177245;
      --success-bg: #E6F4EC;
      --success-border: #BFE3CC;
      --danger-fg: #B42318;
      --danger-bg: #FDECEB;
      --danger-border: #F5C2BE;
      --ink-50: #F5F7FA;
      --ink-100: #EEF2F7;
      --ink-200: #E3E9F1;
      --ink-300: #CBD5E1;
      --ink-400: #8A98AB;
      --ink-500: #5B6B80;
      --ink-700: #334155;
      --ink-900: #0F1B2D;
      --surface: #FFFFFF;
      --code-bg: #13213A;
      --code-fg: #E6EDF7;
      --tbl-c1: #0077bb;
      --tbl-c2: #e07b00;
      --tbl-c3: #009988;
      --tbl-c4: #cc2255;
      --tbl-c5: #7c3aed;
      --tbl-red: #dc2626;
      --tbl-green: #16a34a;
      --tbl-sticky-shadow: 4px 0 10px -4px rgba(15, 23, 42, 0.14);
      --shadow-card: 0 1px 3px rgba(15, 27, 45, 0.08), 0 0 0 1px rgba(15, 27, 45, 0.05);
      --font-sans: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "Helvetica Neue", Arial, "Noto Sans", sans-serif, "Apple Color Emoji", "Segoe UI Emoji";
      --font-mono: "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
      --radius-sm: 6px;
      --radius-md: 10px;
      --radius-lg: 14px;
      --radius-xl: 16px;
    }

    @media (prefers-color-scheme: dark) {
      :root:not([data-theme="light"]) {
        --brand-50: #142036;
        --brand-100: #16284A;
        --brand-200: #2A4673;
        --brand-600: #5C8FDB;
        --brand-700: #7AA5E4;
        --brand-solid: #336FD4;
        --brand-on-solid: #FFFFFF;
        --brand-ring: rgba(92, 143, 219, 0.28);
        --success-fg: #5CC98A;
        --success-bg: #0F2A1C;
        --success-border: #1E4D33;
        --danger-fg: #F2766B;
        --danger-bg: #2E1210;
        --danger-border: #5C2420;
        --ink-50: #0B1220;
        --ink-100: #1A2538;
        --ink-200: #22304A;
        --ink-300: #2F3F5C;
        --ink-400: #6B7A90;
        --ink-500: #94A3B8;
        --ink-700: #C3CEDD;
        --ink-900: #E6EDF7;
        --surface: #121B2C;
        --code-bg: #0A1426;
        --code-fg: #E6EDF7;
        --tbl-c1: #38bdf8;
        --tbl-c2: #fb923c;
        --tbl-c3: #2dd4bf;
        --tbl-c4: #fb7185;
        --tbl-c5: #a78bfa;
        --tbl-red: #f87171;
        --tbl-green: #4ade80;
        --tbl-sticky-shadow: 4px 0 12px -4px rgba(0, 0, 0, 0.55);
        --shadow-card: 0 2px 10px rgba(0, 0, 0, 0.35), 0 0 0 1px rgba(255, 255, 255, 0.08);
      }
    }

    :root[data-theme="dark"] {
      color-scheme: dark;
      --brand-50: #142036;
      --brand-100: #16284A;
      --brand-200: #2A4673;
      --brand-600: #5C8FDB;
      --brand-700: #7AA5E4;
      --brand-solid: #336FD4;
      --brand-on-solid: #FFFFFF;
      --brand-ring: rgba(92, 143, 219, 0.28);
      --success-fg: #5CC98A;
      --success-bg: #0F2A1C;
      --success-border: #1E4D33;
      --danger-fg: #F2766B;
      --danger-bg: #2E1210;
      --danger-border: #5C2420;
      --ink-50: #0B1220;
      --ink-100: #1A2538;
      --ink-200: #22304A;
      --ink-300: #2F3F5C;
      --ink-400: #6B7A90;
      --ink-500: #94A3B8;
      --ink-700: #C3CEDD;
      --ink-900: #E6EDF7;
      --surface: #121B2C;
      --code-bg: #0A1426;
      --code-fg: #E6EDF7;
      --tbl-c1: #38bdf8;
      --tbl-c2: #fb923c;
      --tbl-c3: #2dd4bf;
      --tbl-c4: #fb7185;
      --tbl-c5: #a78bfa;
      --tbl-red: #f87171;
      --tbl-green: #4ade80;
      --tbl-sticky-shadow: 4px 0 12px -4px rgba(0, 0, 0, 0.55);
      --shadow-card: 0 2px 10px rgba(0, 0, 0, 0.35), 0 0 0 1px rgba(255, 255, 255, 0.08);
    }

    :root[data-theme="light"] {
      color-scheme: light;
    }

    *, *::before, *::after { box-sizing: border-box; }

    html, body {
      margin: 0;
      padding: 0;
      background: var(--ink-50);
      color: var(--ink-900);
      font-family: var(--font-sans);
      font-size: 15px;
      line-height: 1.6;
      -webkit-font-smoothing: antialiased;
    }

    .ask-page {
      max-width: 720px;
      margin: 0 auto;
      padding: 24px 16px 48px;
    }

    .ask-topbar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 12px;
      margin-bottom: 14px;
      padding: 0 2px;
    }

    .ask-brand {
      display: inline-flex;
      align-items: center;
      gap: 8px;
      font-size: 13px;
      font-weight: 600;
      color: var(--ink-500);
      letter-spacing: 0.01em;
    }

    .ask-brand-dot {
      width: 8px;
      height: 8px;
      border-radius: 999px;
      background: var(--brand-solid);
      box-shadow: 0 0 0 3px var(--brand-100);
    }

    .ask-topbar-right {
      display: inline-flex;
      align-items: center;
      gap: 8px;
    }

    .ask-pill {
      display: inline-flex;
      align-items: center;
      gap: 5px;
      height: 28px;
      padding: 0 10px;
      border-radius: 999px;
      font-size: 12px;
      font-weight: 600;
      line-height: 1;
      border: 1px solid var(--ink-200);
      background: var(--surface);
      color: var(--ink-500);
    }

    .ask-pill-done {
      background: var(--success-bg);
      border-color: var(--success-border);
      color: var(--success-fg);
    }

    .ask-pill-e2ee {
      background: var(--brand-50);
      border-color: var(--brand-200);
      color: var(--brand-600);
    }

    button.ask-theme-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 28px;
      height: 28px;
      min-height: 0;
      padding: 0;
      margin: 0;
      border-radius: 999px;
      border: 1px solid var(--ink-200);
      background: var(--surface);
      color: var(--ink-500);
      cursor: pointer;
      flex-shrink: 0;
      transition: background 150ms ease, color 150ms ease, border-color 150ms ease;
    }

    button.ask-theme-btn:hover {
      background: var(--ink-100);
      color: var(--ink-900);
      border-color: var(--ink-300);
    }

    .ask-card {
      background: var(--surface);
      border-radius: var(--radius-xl);
      box-shadow: var(--shadow-card);
      padding: 24px;
    }

    .ask-title {
      margin: 0 0 12px;
      font-size: 21px;
      font-weight: 700;
      line-height: 1.35;
      color: var(--ink-900);
      letter-spacing: -0.01em;
      word-break: break-word;
    }

    .ask-body {
      color: var(--ink-700);
      font-size: 15px;
      line-height: 1.65;
      word-break: break-word;
    }

    .ask-divider {
      height: 1px;
      background: var(--ink-200);
      margin: 20px 0;
      border: 0;
    }

    .row { margin-top: 18px; }

    /* Alerts */
    .ok, .err {
      display: flex;
      align-items: flex-start;
      gap: 10px;
      padding: 13px 15px;
      border-radius: var(--radius-md);
      font-size: 14px;
      font-weight: 500;
      line-height: 1.5;
    }
    .ok {
      border: 1px solid var(--success-border);
      background: var(--success-bg);
      color: var(--success-fg);
    }
    .err {
      border: 1px solid var(--danger-border);
      background: var(--danger-bg);
      color: var(--danger-fg);
    }

    /* Buttons */
    button, .ask-btn {
      font-family: var(--font-sans);
      font-size: 14px;
      font-weight: 600;
      line-height: 1.2;
      min-height: 44px;
      padding: 10px 18px;
      border-radius: var(--radius-md);
      border: 1px solid var(--ink-300);
      background: var(--surface);
      color: var(--ink-900);
      cursor: pointer;
      transition: background 150ms ease, border-color 150ms ease, box-shadow 150ms ease, opacity 150ms ease;
    }
    button:hover:not(:disabled) {
      background: var(--ink-50);
      border-color: var(--ink-400);
    }
    button:focus-visible {
      outline: none;
      box-shadow: 0 0 0 3px var(--brand-ring);
    }
    button:disabled {
      opacity: 0.52;
      cursor: not-allowed;
    }
    button.btn-primary, #submitBtn, #e2ee-unlock-btn {
      background: var(--brand-solid);
      border-color: var(--brand-solid);
      color: var(--brand-on-solid);
    }
    button.btn-primary:hover:not(:disabled),
    #submitBtn:hover:not(:disabled),
    #e2ee-unlock-btn:hover:not(:disabled) {
      background: var(--brand-700);
      border-color: var(--brand-700);
    }
    button.btn-danger {
      background: var(--danger-fg);
      border-color: var(--danger-fg);
      color: #FFFFFF;
    }
    button.btn-danger:hover:not(:disabled) {
      opacity: 0.9;
      background: var(--danger-fg);
      border-color: var(--danger-fg);
    }

    .ask-actions {
      display: flex;
      flex-wrap: wrap;
      gap: 10px;
      margin-top: 20px;
    }
    .ask-actions form {
      flex: 1 1 140px;
      margin: 0;
    }
    .ask-actions button {
      width: 100%;
    }

    .ask-submit-bar {
      margin-top: 22px;
      padding-top: 18px;
      border-top: 1px solid var(--ink-200);
    }
    #submitBtn {
      width: 100%;
      min-height: 46px;
      font-size: 15px;
    }

    /* Native inputs (MCD + E2EE) */
    input[type="text"],
    input[type="password"],
    input[type="number"],
    input[type="email"],
    input[type="url"],
    input[type="date"],
    input[type="time"],
    input[type="datetime-local"],
    select,
    textarea {
      width: 100%;
      min-height: 44px;
      padding: 10px 12px;
      font-family: var(--font-sans);
      font-size: 16px;
      line-height: 1.45;
      color: var(--ink-900);
      background: var(--surface);
      border: 1px solid var(--ink-300);
      border-radius: var(--radius-md);
      transition: border-color 150ms ease, box-shadow 150ms ease, background 150ms ease;
    }
    textarea {
      min-height: 96px;
      resize: vertical;
    }
    select {
      appearance: none;
      -webkit-appearance: none;
      padding-right: 36px;
      background-image: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='16' height='16' viewBox='0 0 24 24' fill='none' stroke='%235B6B80' stroke-width='2' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='m6 9 6 6 6-6'/%3E%3C/svg%3E");
      background-repeat: no-repeat;
      background-position: right 12px center;
      background-size: 16px 16px;
    }
    input:focus, select:focus, textarea:focus {
      outline: none;
      border-color: var(--brand-solid);
      box-shadow: 0 0 0 3px var(--brand-ring);
    }
    input:disabled, select:disabled, textarea:disabled {
      background: var(--ink-100);
      color: var(--ink-400);
      cursor: not-allowed;
    }

    .ask-field-label, .submit-form label {
      display: block;
      margin: 0 0 6px;
      font-size: 13.5px;
      font-weight: 600;
      color: var(--ink-900);
    }

    /* E2EE unlock card */
    #e2ee-unlock {
      margin-top: 0;
    }
    #e2ee-unlock .ask-unlock-title {
      margin: 0 0 6px;
      font-size: 17px;
      font-weight: 700;
      color: var(--ink-900);
    }
    #e2ee-unlock .ask-unlock-desc {
      margin: 0 0 14px;
      font-size: 14px;
      color: var(--ink-500);
    }
    #e2ee-unlock .row {
      margin-top: 12px;
    }
    #e2ee-unlock-btn {
      width: 100%;
    }

    /* JSON Forms (@jsonforms/vanilla-renderers) theme */
    #app .vertical-layout {
      display: flex;
      flex-direction: column;
      gap: 16px;
    }
    #app .horizontal-layout {
      display: flex;
      flex-wrap: wrap;
      gap: 14px;
    }
    #app .horizontal-layout-item {
      flex: 1 1 220px;
      min-width: 0;
    }
    #app .vertical-layout-item {
      min-width: 0;
    }
    #app .group-layout {
      margin: 0;
      padding: 16px;
      border: 1px solid var(--ink-200);
      border-radius: var(--radius-lg);
      background: var(--ink-50);
    }
    #app .group-layout > legend {
      padding: 0 8px;
      font-size: 13px;
      font-weight: 700;
      color: var(--ink-700);
    }
    #app .control {
      display: flex;
      flex-direction: column;
      gap: 6px;
    }
    #app .control > label {
      display: block;
      margin: 0;
      font-size: 13.5px;
      font-weight: 600;
      color: var(--ink-900);
    }
    #app .control .input-description,
    #app .control .description {
      font-size: 12.5px;
      color: var(--ink-500);
      line-height: 1.45;
    }
    #app .control .validation,
    #app .control .validation_error {
      font-size: 12.5px;
      font-weight: 500;
      color: var(--danger-fg);
      line-height: 1.4;
    }
    #app .control .validation:empty {
      display: none;
    }
    #app .control input[type="radio"] {
      width: auto;
      min-height: auto;
      margin: 0 8px 0 0;
      accent-color: var(--brand-solid);
    }
    #app .label-control {
      font-size: 14px;
      font-weight: 600;
      color: var(--ink-700);
    }

    /* Custom Boolean Toggle Renderer */
    #app .ask-toggle-control {
      gap: 4px;
    }
    #app .ask-toggle-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 14px;
      min-height: 48px;
      padding: 10px 14px;
      margin: 0;
      border: 1px solid var(--ink-200);
      border-radius: var(--radius-md);
      background: var(--ink-50);
      cursor: pointer;
      transition: border-color 150ms ease, background 150ms ease;
    }
    #app .ask-toggle-row:hover {
      border-color: var(--ink-300);
    }
    #app .ask-toggle-text {
      display: flex;
      flex-direction: column;
      gap: 2px;
      min-width: 0;
    }
    #app .ask-toggle-label {
      font-size: 14px;
      font-weight: 600;
      color: var(--ink-900);
    }
    #app .ask-toggle-desc {
      font-size: 12.5px;
      font-weight: 400;
      color: var(--ink-500);
    }
    #app .ask-switch {
      position: relative;
      display: inline-flex;
      flex-shrink: 0;
      width: 44px;
      height: 26px;
    }
    #app .ask-switch input {
      position: absolute;
      opacity: 0;
      width: 100%;
      height: 100%;
      margin: 0;
      min-height: 0;
      cursor: pointer;
    }
    #app .ask-switch-track {
      width: 44px;
      height: 26px;
      border-radius: 999px;
      background: var(--ink-300);
      transition: background 180ms ease;
      position: relative;
    }
    #app .ask-switch-thumb {
      position: absolute;
      top: 3px;
      left: 3px;
      width: 20px;
      height: 20px;
      border-radius: 999px;
      background: #FFFFFF;
      box-shadow: 0 1px 3px rgba(15, 27, 45, 0.22);
      transition: transform 180ms ease;
    }
    #app .ask-switch input:checked + .ask-switch-track {
      background: var(--brand-solid);
    }
    #app .ask-switch input:checked + .ask-switch-track .ask-switch-thumb {
      transform: translateX(18px);
    }
    #app .ask-switch input:focus-visible + .ask-switch-track {
      box-shadow: 0 0 0 3px var(--brand-ring);
    }

    /* Custom Collapsible / Label / Readonly Renderers */
    .ask-collapsible {
      border: 1px solid var(--ink-200);
      border-radius: var(--radius-lg);
      background: var(--ink-50);
      overflow: hidden;
    }
    .ask-collapsible-summary {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 10px;
      padding: 12px 14px;
      font-size: 14px;
      font-weight: 600;
      color: var(--ink-900);
      cursor: pointer;
      user-select: none;
      list-style: none;
      transition: background 150ms ease;
    }
    .ask-collapsible-summary::-webkit-details-marker { display: none; }
    .ask-collapsible-summary::after {
      content: "";
      width: 16px;
      height: 16px;
      flex-shrink: 0;
      background: currentColor;
      opacity: 0.55;
      -webkit-mask: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='black' stroke-width='2.2' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='m6 9 6 6 6-6'/%3E%3C/svg%3E") center/contain no-repeat;
      mask: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24' fill='none' stroke='black' stroke-width='2.2' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='m6 9 6 6 6-6'/%3E%3C/svg%3E") center/contain no-repeat;
      transition: transform 180ms ease;
    }
    .ask-collapsible[open] > .ask-collapsible-summary::after {
      transform: rotate(180deg);
    }
    .ask-collapsible-summary:hover {
      background: var(--ink-100);
    }
    .ask-collapsible-body {
      padding: 14px;
      border-top: 1px solid var(--ink-200);
      background: var(--surface);
      display: flex;
      flex-direction: column;
      gap: 14px;
    }
    .ask-label-card {
      padding: 14px 16px;
      border: 1px solid var(--ink-200);
      border-radius: var(--radius-lg);
      background: var(--ink-50);
    }
    .ask-readonly-block {
      padding: 12px 14px;
      border: 1px solid var(--ink-200);
      border-radius: var(--radius-md);
      background: var(--ink-50);
      color: var(--ink-700);
      font-size: 14px;
      line-height: 1.6;
    }
    .ask-pre-wrap {
      white-space: pre-wrap;
      word-break: break-word;
    }

    /* Markdown typography (aligned with ServerChan Max Web) */
    .markdown-body {
      color: var(--ink-700);
      font-size: 14.5px;
      line-height: 1.68;
      word-break: break-word;
    }
    .markdown-body > :first-child { margin-top: 0; }
    .markdown-body > :last-child { margin-bottom: 0; }
    .markdown-body h1, .markdown-body h2, .markdown-body h3, .markdown-body h4 {
      margin: 1.1em 0 0.5em;
      font-weight: 700;
      line-height: 1.35;
      color: var(--ink-900);
    }
    .markdown-body h1 { font-size: 18px; }
    .markdown-body h2 { font-size: 16px; padding-bottom: 6px; border-bottom: 1px solid var(--ink-200); }
    .markdown-body h3 { font-size: 15px; }
    .markdown-body h4 { font-size: 14px; }
    .markdown-body p { margin: 0.6em 0; }
    .markdown-body strong { font-weight: 600; color: var(--ink-900); }
    .markdown-body a {
      color: var(--brand-600);
      text-decoration: underline;
      text-underline-offset: 2px;
      word-break: break-all;
    }
    .markdown-body a:hover { color: var(--brand-700); }
    .markdown-body ul, .markdown-body ol {
      margin: 0.6em 0;
      padding-left: 1.4em;
    }
    .markdown-body li { margin: 0.25em 0; }
    .markdown-body blockquote {
      margin: 0.8em 0;
      padding: 10px 14px;
      border-left: 3px solid var(--brand-solid);
      background: var(--brand-50);
      border-radius: 0 var(--radius-sm) var(--radius-sm) 0;
      color: var(--ink-700);
    }
    .markdown-body blockquote > :first-child { margin-top: 0; }
    .markdown-body blockquote > :last-child { margin-bottom: 0; }
    .markdown-body hr {
      border: 0;
      height: 1px;
      background: var(--ink-200);
      margin: 14px 0;
    }
    .markdown-body code {
      font-family: var(--font-mono);
      font-size: 0.88em;
      padding: 2px 6px;
      border-radius: 5px;
      background: var(--ink-100);
      color: var(--ink-900);
    }
    .markdown-body pre {
      margin: 0.8em 0;
      padding: 12px 14px;
      border-radius: var(--radius-md);
      background: var(--code-bg);
      color: var(--code-fg);
      overflow-x: auto;
      line-height: 1.55;
      -webkit-overflow-scrolling: touch;
    }
    .markdown-body pre code {
      padding: 0;
      background: transparent;
      color: inherit;
      font-size: 13px;
    }
    .markdown-body .md-table-wrap:not(.readpush-table-wrap) {
      margin: 0.85em 0;
      overflow-x: auto;
      -webkit-overflow-scrolling: touch;
      border: 1px solid var(--ink-200);
      border-radius: var(--radius-md);
      background: var(--surface);
    }
    .markdown-body table:not(.rp-table) {
      width: 100%;
      border-collapse: collapse;
      font-size: 13.5px;
      line-height: 1.5;
    }
    .markdown-body table:not(.rp-table) th, .markdown-body table:not(.rp-table) td {
      padding: 8px 12px;
      text-align: left;
      border-bottom: 1px solid var(--ink-200);
      vertical-align: top;
    }
    .markdown-body table:not(.rp-table) th {
      font-weight: 600;
      color: var(--ink-900);
      background: var(--ink-100);
      white-space: nowrap;
    }
    .markdown-body table:not(.rp-table) tbody tr:last-child td {
      border-bottom: 0;
    }
    .markdown-body table:not(.rp-table) tbody tr:hover td {
      background: var(--ink-50);
    }
    .markdown-body img {
      max-width: 100%;
      height: auto;
      border-radius: var(--radius-md);
      margin: 0.6em 0;
      display: block;
    }

    /* Markdown wide table + 90deg landscape fullscreen viewer (aligned with ServerChan Max Web) */
    .readpush-table-block {
      margin: 0.75rem 0 1rem;
    }
    .readpush-table-bar {
      display: none;
      align-items: center;
      justify-content: flex-end;
      min-height: 28px;
      margin-bottom: 4px;
    }
    .readpush-table-block.is-overflow > .readpush-table-bar {
      display: flex;
    }
    button.readpush-table-expand-btn {
      display: inline-flex;
      align-items: center;
      gap: 4px;
      min-height: 28px;
      height: 28px;
      padding: 0 4px;
      border: none;
      background: transparent;
      color: var(--ink-500);
      font-size: 12px;
      font-weight: 500;
      line-height: 1;
      cursor: pointer;
    }
    button.readpush-table-expand-btn:hover {
      background: transparent;
      color: var(--ink-900);
    }
    .readpush-table-shell {
      position: relative;
      border-radius: var(--radius-md);
      border: 1px solid var(--ink-200);
      overflow: hidden;
      background: var(--surface);
    }
    .readpush-table-shell::after {
      content: "";
      position: absolute;
      top: 0;
      right: 0;
      bottom: 0;
      width: 24px;
      pointer-events: none;
      background: linear-gradient(90deg, transparent, var(--surface));
      opacity: 0;
      transition: opacity 0.18s ease;
    }
    .readpush-table-block.has-more-right .readpush-table-shell::after {
      opacity: 0.94;
    }
    .readpush-table-shell .md-table-wrap,
    .readpush-table-wrap {
      width: 100%;
      margin: 0;
      border: 0;
      border-radius: 0;
      overflow-x: auto;
      -webkit-overflow-scrolling: touch;
      overscroll-behavior-x: contain;
    }
    table.rp-table {
      display: table;
      width: max-content;
      min-width: 100%;
      margin: 0;
      border-collapse: separate;
      border-spacing: 0;
      font-size: 13px;
      line-height: 1.45;
      font-variant-numeric: tabular-nums;
      overflow-wrap: normal;
      word-break: normal;
    }
    table.rp-table th,
    table.rp-table td {
      border-bottom: 1px solid var(--ink-100);
      border-right: 1px solid var(--ink-100);
      padding: 7px 11px;
      text-align: left;
      vertical-align: middle;
    }
    table.rp-table th:last-child,
    table.rp-table td:last-child {
      border-right: none;
    }
    table.rp-table tbody tr:last-child td {
      border-bottom: none;
    }
    table.rp-table th {
      position: relative;
      background: var(--ink-50);
      color: var(--ink-700);
      font-weight: 700;
      white-space: nowrap;
      border-bottom: 1px solid var(--ink-200);
      cursor: pointer;
      user-select: none;
      -webkit-user-select: none;
      transition: background-color 0.14s ease, color 0.14s ease;
    }
    table.rp-table th:active {
      background: var(--brand-100);
    }
    table.rp-table td {
      max-width: 22rem;
      white-space: normal;
      overflow-wrap: break-word;
      background: var(--surface);
      color: var(--ink-900);
    }
    @media (max-width: 639px) {
      .readpush-table-block.is-two-col table.rp-table {
        width: 100%;
        min-width: 100%;
        table-layout: auto;
      }
      .readpush-table-block.is-two-col table.rp-table th:first-child,
      .readpush-table-block.is-two-col table.rp-table td:first-child {
        width: 35%;
        max-width: 35%;
        white-space: normal;
        overflow-wrap: break-word;
      }
      .readpush-table-block.is-two-col table.rp-table th:last-child,
      .readpush-table-block.is-two-col table.rp-table td:last-child {
        max-width: none;
        white-space: normal;
        overflow-wrap: break-word;
      }
      .readpush-table-block:not(.is-two-col) table.rp-table td:not(.is-num-col) {
        max-width: 17rem;
      }
    }
    table.rp-table tbody tr:nth-child(even) td {
      background: var(--ink-50);
    }
    table.rp-table tbody td:first-child {
      color: var(--ink-900);
      font-weight: 500;
    }
    table.rp-table th.is-num-col,
    table.rp-table td.is-num-col {
      text-align: right;
      white-space: nowrap;
      font-family: var(--font-mono);
    }
    .readpush-table-block.is-sticky-col table.rp-table th:first-child,
    .readpush-table-block.is-sticky-col table.rp-table td:first-child {
      position: sticky;
      left: 0;
      z-index: 2;
      box-shadow: var(--tbl-sticky-shadow);
    }
    .readpush-table-block.is-sticky-col table.rp-table thead th:first-child {
      z-index: 3;
      background: var(--ink-50);
    }
    .readpush-table-block.is-sticky-col table.rp-table tbody tr:nth-child(odd) td:first-child {
      background: var(--surface);
    }
    .readpush-table-block.is-sticky-col table.rp-table tbody tr:nth-child(even) td:first-child {
      background: var(--ink-50);
    }
    .readpush-table-block.is-sticky-col.is-sticky-capped table.rp-table th:first-child,
    .readpush-viewer-body.is-native-scale.sticky-col.is-sticky-capped table.rp-table th:first-child {
      max-width: var(--rp-sticky-max-w, 40%);
      width: var(--rp-sticky-max-w, 40%);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .readpush-table-block.is-sticky-col.is-sticky-capped table.rp-table td:first-child,
    .readpush-viewer-body.is-native-scale.sticky-col.is-sticky-capped table.rp-table td:first-child {
      max-width: var(--rp-sticky-max-w, 40%);
      width: var(--rp-sticky-max-w, 40%);
      white-space: normal;
      overflow-wrap: break-word;
    }

    /* 5-color + red/green header bottom indicator & cell colors */
    table.rp-table thead th.th-mode-c1 { color: var(--tbl-c1); box-shadow: inset 0 -2px 0 var(--tbl-c1); }
    table.rp-table thead th.th-mode-c2 { color: var(--tbl-c2); box-shadow: inset 0 -2px 0 var(--tbl-c2); }
    table.rp-table thead th.th-mode-c3 { color: var(--tbl-c3); box-shadow: inset 0 -2px 0 var(--tbl-c3); }
    table.rp-table thead th.th-mode-c4 { color: var(--tbl-c4); box-shadow: inset 0 -2px 0 var(--tbl-c4); }
    table.rp-table thead th.th-mode-c5 { color: var(--tbl-c5); box-shadow: inset 0 -2px 0 var(--tbl-c5); }
    table.rp-table thead th.th-mode-cn::after,
    table.rp-table thead th.th-mode-intl::after {
      content: "";
      position: absolute;
      left: 0;
      right: 0;
      bottom: 0;
      height: 2px;
      pointer-events: none;
    }
    table.rp-table thead th.th-mode-cn::after {
      background: linear-gradient(90deg, var(--tbl-red) 50%, var(--tbl-green) 50%);
    }
    table.rp-table thead th.th-mode-intl::after {
      background: linear-gradient(90deg, var(--tbl-green) 50%, var(--tbl-red) 50%);
    }
    table.rp-table td.col-c1 { font-weight: 700; color: var(--tbl-c1) !important; }
    table.rp-table td.col-c2 { font-weight: 700; color: var(--tbl-c2) !important; }
    table.rp-table td.col-c3 { font-weight: 700; color: var(--tbl-c3) !important; }
    table.rp-table td.col-c4 { font-weight: 700; color: var(--tbl-c4) !important; }
    table.rp-table td.col-c5 { font-weight: 700; color: var(--tbl-c5) !important; }
    table.rp-table td.col-red { font-weight: 700; color: var(--tbl-red) !important; }
    table.rp-table td.col-green { font-weight: 700; color: var(--tbl-green) !important; }

    /* Fullscreen / 90deg virtual landscape table viewer */
    .readpush-viewer-backdrop {
      position: fixed;
      inset: 0;
      z-index: 9000;
      background: var(--surface);
      touch-action: none;
      overscroll-behavior: contain;
    }
    .readpush-viewer-stage {
      position: fixed;
      top: 50%;
      left: 50%;
      display: flex;
      flex-direction: column;
      background: var(--surface);
      color: var(--ink-700);
      overflow: hidden;
      width: var(--rp-vp-w, 100vw);
      height: var(--rp-vp-h, 100vh);
      transform: translate(-50%, -50%);
      padding-top: env(safe-area-inset-top, 0px);
      padding-bottom: env(safe-area-inset-bottom, 0px);
      padding-left: env(safe-area-inset-left, 0px);
      padding-right: env(safe-area-inset-right, 0px);
    }
    .readpush-viewer-stage.is-rotated {
      width: var(--rp-vp-h, 100vh);
      height: var(--rp-vp-w, 100vw);
      transform: translate(-50%, -50%) rotate(90deg);
      padding-left: max(12px, env(safe-area-inset-top, 0px));
      padding-right: max(12px, env(safe-area-inset-bottom, 0px));
      padding-top: env(safe-area-inset-right, 0px);
      padding-bottom: env(safe-area-inset-left, 0px);
    }
    .readpush-viewer-toolbar {
      flex: 0 0 auto;
      height: 44px;
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 8px;
      padding: 0 10px;
      border-bottom: 1px solid var(--ink-200);
      background: var(--ink-50);
    }
    .readpush-viewer-title-group {
      flex: 1 1 auto;
      display: flex;
      align-items: center;
      gap: 10px;
      min-width: 0;
      overflow: hidden;
    }
    .readpush-viewer-badge {
      flex: 0 0 auto;
      font-size: 11.5px;
      padding: 2px 8px;
      border-radius: 9999px;
      background: var(--brand-100);
      color: var(--brand-600);
      font-weight: 700;
      font-variant-numeric: tabular-nums;
    }
    .readpush-viewer-hint {
      font-size: 11.5px;
      color: var(--ink-400);
      white-space: nowrap;
      overflow: hidden;
      text-overflow: ellipsis;
      min-width: 0;
    }
    button.readpush-viewer-reset-btn {
      display: inline-flex;
      align-items: center;
      gap: 4px;
      min-height: 0;
      height: 28px;
      padding: 0 4px;
      border: none;
      background: transparent;
      color: var(--ink-500);
      font-size: 11.5px;
      font-weight: 500;
      line-height: 1;
      cursor: pointer;
      flex: 0 0 auto;
      white-space: nowrap;
    }
    button.readpush-viewer-reset-btn:hover {
      background: transparent;
      color: var(--ink-900);
    }
    .readpush-viewer-controls {
      flex: 0 0 auto;
      display: flex;
      align-items: center;
      gap: 5px;
    }
    .readpush-zoom-group {
      display: inline-flex;
      align-items: center;
      border: 1px solid var(--ink-200);
      border-radius: 8px;
      background: var(--surface);
      overflow: hidden;
    }
    button.readpush-z-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-height: 0;
      width: 28px;
      height: 28px;
      padding: 0;
      border: none;
      border-radius: 0;
      background: transparent;
      color: var(--ink-700);
      cursor: pointer;
    }
    button.readpush-z-btn:disabled {
      opacity: 0.35;
      cursor: default;
    }
    .readpush-z-pct {
      min-width: 40px;
      padding: 0 4px;
      height: 28px;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      border-left: 1px solid var(--ink-100);
      border-right: 1px solid var(--ink-100);
      color: var(--ink-500);
      font-size: 11.5px;
      font-weight: 700;
      font-variant-numeric: tabular-nums;
    }
    button.readpush-v-btn {
      display: inline-flex;
      align-items: center;
      gap: 4px;
      min-height: 0;
      height: 30px;
      padding: 0 9px;
      border-radius: 8px;
      border: 1px solid var(--ink-200);
      background: var(--surface);
      color: var(--ink-700);
      font-size: 12px;
      font-weight: 500;
      cursor: pointer;
      white-space: nowrap;
    }
    button.readpush-v-btn.active,
    button.readpush-v-btn-reset {
      border-color: var(--brand-solid);
      background: var(--brand-50);
      color: var(--brand-600);
      font-weight: 700;
    }
    button.readpush-v-btn:disabled {
      opacity: 0.4;
      cursor: default;
    }
    button.readpush-v-btn-close {
      border-color: transparent;
      background: var(--brand-solid);
      color: var(--brand-on-solid);
      font-weight: 700;
      padding: 0 11px;
    }
    button.readpush-v-btn-close:hover {
      background: var(--brand-700);
      border-color: transparent;
    }
    .readpush-viewer-body {
      flex: 1 1 auto;
      overflow: auto;
      -webkit-overflow-scrolling: touch;
      overscroll-behavior: contain;
      touch-action: pan-x pan-y;
      background: var(--surface);
      position: relative;
    }
    .readpush-scale-sizer {
      position: relative;
      min-width: 100%;
    }
    .readpush-scale-canvas {
      transform-origin: 0 0;
      will-change: transform;
    }
    .readpush-viewer-body table.rp-table td {
      max-width: 24rem;
    }
    .readpush-viewer-body table.rp-table td.is-num-col {
      max-width: none;
      white-space: nowrap;
    }
    .readpush-viewer-body.is-native-scale table.rp-table thead th {
      position: sticky;
      top: 0;
      z-index: 3;
    }
    .readpush-viewer-body.is-native-scale.sticky-col table.rp-table th:first-child,
    .readpush-viewer-body.is-native-scale.sticky-col table.rp-table td:first-child {
      position: sticky;
      left: 0;
      z-index: 2;
      box-shadow: var(--tbl-sticky-shadow);
    }
    .readpush-viewer-body.is-native-scale.sticky-col table.rp-table thead th:first-child {
      z-index: 4;
      background: var(--ink-50);
    }
    .readpush-viewer-body.is-native-scale.sticky-col table.rp-table tbody tr:nth-child(odd) td:first-child {
      background: var(--surface);
    }
    .readpush-viewer-body.is-native-scale.sticky-col table.rp-table tbody tr:nth-child(even) td:first-child {
      background: var(--ink-50);
    }

    @media (max-width: 560px) {
      .ask-page { padding: 14px 12px 36px; }
      .ask-card { padding: 18px 16px; border-radius: var(--radius-lg); }
      .ask-title { font-size: 19px; }
    }
  </style>
</head>
<body>
  <div class="ask-page">
    <div class="ask-topbar">
      <span class="ask-brand"><span class="ask-brand-dot" aria-hidden="true"></span>Ask4Me</span>
      <span class="ask-topbar-right">
        {{if .E2EE}}<span class="ask-pill ask-pill-e2ee">E2EE</span>{{end}}
        {{if .Done}}
          <span class="ask-pill ask-pill-done">已提交</span>
        {{else}}
          <span class="ask-pill">待确认</span>
        {{end}}
        <button id="ask-theme-toggle" class="ask-theme-btn" type="button" aria-label="切换明暗主题" title="切换明暗主题">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>
        </button>
      </span>
    </div>

    {{if .E2EE}}
    <div id="e2ee-unlock" class="ask-card">
      <p class="ask-unlock-title">端到端加密消息</p>
      <p class="ask-unlock-desc">此消息已加密，请输入口令在本地浏览器解密查看。</p>
      <div id="e2ee-err" class="err" style="display:none;margin-bottom:12px"></div>
      <input id="e2ee-password" type="password" autocomplete="off" placeholder="输入解密口令"/>
      <div class="row">
        <button id="e2ee-unlock-btn" type="button">解密查看</button>
      </div>
    </div>
    {{end}}

    {{if and .E2EE .Done}}
    <div class="ok" style="margin-top:16px">Submitted.</div>
    {{end}}

    <div id="secure" class="ask-card" {{if .E2EE}}style="display:none"{{end}}>
      <h1 class="ask-title">{{.Title}}</h1>
      <div id="body" class="ask-body ask-pre-wrap">{{.Body}}</div>

      {{if .Done}}
        <hr class="ask-divider"/>
        {{if not .E2EE}}<div class="ok">Submitted.</div>{{end}}
        {{if .JsonForms}}
        <div class="row">
          <button type="button" onclick="window.close()">关闭窗口</button>
        </div>
        {{end}}
      {{else}}
        <hr class="ask-divider"/>
        {{if .JsonForms}}
          <div>
            <div id="app">Loading...</div>
            <div id="err" class="row" style="display:none"></div>
            <noscript>
              <div class="err">JavaScript is required to render this form.</div>
            </noscript>
            <form id="submitForm" class="ask-submit-bar" method="post" action="./submit?k={{urlquery .Token}}">
              <input type="hidden" name="payload_json" id="payload_json" value=""/>
              <button id="submitBtn" type="submit">Submit</button>
            </form>
          </div>
        {{else}}
          {{if .Buttons}}
            <div class="ask-actions">
              {{range .Buttons}}
                <form method="post" action="./submit?k={{urlquery $.Token}}">
                  <input type="hidden" name="action" value="{{.Value}}"/>
                  <button type="submit"{{if .Style}} class="btn-{{.Style}}"{{end}}>{{.Label}}</button>
                </form>
              {{end}}
            </div>
          {{end}}

          {{if .Input}}
            <div class="row">
              <form class="submit-form" method="post" action="./submit?k={{urlquery .Token}}">
                <label>{{.Input.Label}}</label>
                <input type="text" name="text" value="" placeholder="请输入内容..."/>
                <div class="ask-submit-bar">
                  <button type="submit" class="btn-primary" style="width:100%">{{.Input.Submit}}</button>
                </div>
              </form>
            </div>
          {{end}}
        {{end}}
      {{end}}
    </div>
  </div>

  {{if .E2EE}}<script src="/static/e2ee.bundle.js?v={{assetVer}}"></script>{{end}}
  {{if .JsonForms}}<script src="/static/jsonforms.bundle.js?v={{assetVer}}"></script>{{else}}<script src="/static/markdown.bundle.js?v={{assetVer}}"></script>{{end}}
  <script>
    (function () {
      try {
        var savedTheme = localStorage.getItem("ask4me_theme");
        if (savedTheme === "dark" || savedTheme === "light") {
          document.documentElement.setAttribute("data-theme", savedTheme);
        }
      } catch (e) {}

      var themeBtn = document.getElementById("ask-theme-toggle");
      if (themeBtn) {
        themeBtn.addEventListener("click", function () {
          var cur = document.documentElement.getAttribute("data-theme");
          var prefersDark = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches;
          var isDark = cur === "dark" || (!cur && prefersDark);
          var next = isDark ? "light" : "dark";
          document.documentElement.setAttribute("data-theme", next);
          try { localStorage.setItem("ask4me_theme", next); } catch (e) {}
        });
      }

      var E2EE = {{if .E2EE}}true{{else}}false{{end}};
      var E2EE_ANSWERS = {{if .E2EEAnswers}}true{{else}}false{{end}};
      var E2EE_SALT = "{{.E2EESalt}}";
      var E2EE_ITERATIONS = {{.E2EEIterations}};
      var JSON_FORMS = {{if .JsonForms}}true{{else}}false{{end}};
      var DONE = {{if .Done}}true{{else}}false{{end}};
      var SECURE = document.getElementById("secure");
      var UNLOCK = document.getElementById("e2ee-unlock");
      var UNLOCK_ERR = document.getElementById("e2ee-err");
      var cryptoKey = null;

      function enhanceTables() {
        var mdApi = window.Ask4MeJsonForms || window.Ask4MeMarkdown;
        if (mdApi && mdApi.enhanceMarkdownTables && SECURE) {
          mdApi.enhanceMarkdownTables(SECURE);
        }
      }

      function renderBody() {
        var bodyEl = document.getElementById("body");
        if (!bodyEl) return;
        var mdApi = window.Ask4MeJsonForms || window.Ask4MeMarkdown;
        if (mdApi && mdApi.renderBodyElement) {
          bodyEl.classList.remove("ask-pre-wrap");
          mdApi.renderBodyElement(bodyEl);
        }
        enhanceTables();
      }

      if (window.MutationObserver && SECURE) {
        var mo = new MutationObserver(function () { enhanceTables(); });
        mo.observe(SECURE, { childList: true, subtree: true });
      }

      function showUnlockError(message) {
        if (!UNLOCK_ERR) return;
        UNLOCK_ERR.className = "err";
        UNLOCK_ERR.textContent = message;
        UNLOCK_ERR.style.display = "flex";
      }
      function clearUnlockError() {
        if (UNLOCK_ERR) UNLOCK_ERR.style.display = "none";
      }
      function reveal() {
        if (UNLOCK) UNLOCK.style.display = "none";
        if (SECURE) SECURE.style.display = "";
        var h1 = SECURE ? SECURE.querySelector("h1") : null;
        if (h1) document.title = h1.textContent;
        enhanceTables();
        if (window.requestAnimationFrame) {
          window.requestAnimationFrame(enhanceTables);
        }
      }

      async function decryptTextNodes(root, key) {
        var api = window.Ask4MeE2EE;
        if (!api || !root) return;
        var walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT, null);
        var nodes = [];
        while (walker.nextNode()) nodes.push(walker.currentNode);
        for (var i = 0; i < nodes.length; i++) {
          var v = nodes[i].nodeValue;
          if (v && v.indexOf("enc:v1:") >= 0) {
            nodes[i].nodeValue = await api.replaceTokens(v, key);
          }
        }
      }

      function mountJsonForms(key) {
        var api = window.Ask4MeJsonForms;
        if (!api || !api.mount) {
          showUnlockError("Failed to load form renderer.");
          return;
        }
        api.mount({
          specUrl: "./spec?k={{urlquery .Token}}",
          appId: "app",
          errId: "err",
          submitBtnId: "submitBtn",
          payloadInputId: "payload_json",
          formId: "submitForm",
          cryptoKey: key || undefined,
          e2eeAnswers: E2EE_ANSWERS,
          onReady: reveal,
          onError: showUnlockError
        });
      }

      async function unlock(password) {
        clearUnlockError();
        var api = window.Ask4MeE2EE;
        if (!api) {
          showUnlockError("Failed to load decryptor.");
          return;
        }
        try {
          cryptoKey = await api.deriveKey(password, E2EE_SALT, E2EE_ITERATIONS);
          await decryptTextNodes(SECURE, cryptoKey);
          renderBody();
          if (JSON_FORMS && !DONE) {
            mountJsonForms(cryptoKey);
            return;
          }
          reveal();
        } catch (e) {
          showUnlockError("口令错误或内容已损坏，请重试。");
        }
      }

      if (E2EE) {
        var btn = document.getElementById("e2ee-unlock-btn");
        var pwd = document.getElementById("e2ee-password");
        if (btn) btn.addEventListener("click", function () { unlock(pwd ? pwd.value : ""); });
        if (pwd) pwd.addEventListener("keydown", function (e) {
          if (e.key === "Enter") { e.preventDefault(); unlock(pwd.value); }
        });
      } else {
        renderBody();
        if (JSON_FORMS && !DONE) {
          mountJsonForms(null);
        }
      }

      if (E2EE && E2EE_ANSWERS) {
        var forms = document.querySelectorAll("form.submit-form");
        for (var i = 0; i < forms.length; i++) {
          (function (form) {
            form.addEventListener("submit", function (e) {
              var input = form.querySelector('input[name="text"]');
              if (!input) return;
              if (!input.value.trim()) return;
              if (!cryptoKey) {
                e.preventDefault();
                showUnlockError("请先输入口令。");
                return;
              }
              e.preventDefault();
              window.Ask4MeE2EE.encryptString(input.value, cryptoKey).then(function (token) {
                input.value = token;
                form.submit();
              }).catch(function () {
                showUnlockError("加密失败，请重试。");
              });
            });
          })(forms[i]);
        }
      }
    })();
  </script>
</body>
</html>`))

type server struct {
	cfg            Config
	db             *store
	hub            *runtimeHub
	tenants        *tenantRegistry
	sendServerChan func(sendkey, title, desp string, options *serverchan_sdk.ScSendOptions) (*serverchan_sdk.ScSendResponse, error)
}

func (s *server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, fromQuery := extractAPIKey(r)
		if key == "" {
			s.writeUnauthorized(w)
			return
		}

		var t tenant
		if !s.cfg.MultiUser.Enabled {
			if subtle.ConstantTimeCompare([]byte(key), []byte(s.cfg.APIKey)) != 1 {
				s.writeUnauthorized(w)
				return
			}
			t = tenant{KeyHash: sha256Hex(key), Name: "single"}
		} else {
			if fromQuery {
				http.Error(w, "use Authorization: Bearer <key>; query key is disabled in multi-user mode", http.StatusUnauthorized)
				return
			}
			var ok bool
			t, ok = s.resolveTenant(key)
			if !ok {
				s.writeUnauthorized(w)
				return
			}
		}

		ctx := context.WithValue(r.Context(), tenantContextKey{}, t)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	if distFS, err := fs.Sub(uiDistEmbedFS, "ui/dist"); err == nil {
		fsHandler := http.FileServer(http.FS(distFS))
		mux.Handle("/static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/") {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Cache-Control", "public, max-age=86400")
			fsHandler.ServeHTTP(w, r)
		})))
	}
	mux.Handle("/v1/ask", s.auth(http.HandlerFunc(s.handleAsk)))
	mux.HandleFunc("/r/", s.handleUser)
	return mux
}

func (s *server) handleAsk(w http.ResponseWriter, r *http.Request) {
	if parseBoolQuery(r.URL.Query().Get("stream")) {
		s.handleAskSSE(w, r)
		return
	}
	s.handleAskJSON(w, r)
}

func parseBoolQuery(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "t", "true", "y", "yes", "on":
		return true
	default:
		return false
	}
}

func (s *server) isTerminalEventType(typ string) bool {
	switch typ {
	case "user.submitted", "request.expired", "notify.failed":
		return true
	default:
		return false
	}
}

type askWaitResponse struct {
	RequestID     string          `json:"request_id"`
	LastEventType string          `json:"last_event_type"`
	LastEventID   string          `json:"last_event_id"`
	Data          json.RawMessage `json:"data"`
}

func (s *server) writeAskWaitResponse(w http.ResponseWriter, requestID string, ev Event) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Ask4Me-Request-Id", requestID)
	_ = json.NewEncoder(w).Encode(askWaitResponse{
		RequestID:     requestID,
		LastEventType: ev.Type,
		LastEventID:   ev.ID,
		Data:          ev.Data,
	})
}

func (s *server) getTerminalEventFromDB(ctx context.Context, requestID string) (Event, bool, error) {
	return s.db.getLatestEventByTypes(ctx, requestID, []string{"user.submitted", "request.expired", "notify.failed"})
}

func (s *server) waitTerminalEvent(ctx context.Context, requestID string) (Event, error) {
	if tev, ok := s.hub.getTerminal(requestID); ok {
		return tev, nil
	}
	if ev, ok, err := s.getTerminalEventFromDB(ctx, requestID); err != nil {
		return Event{}, err
	} else if ok {
		return ev, nil
	}

	ch, unsub := s.hub.subscribe(requestID)
	defer unsub()

	for {
		select {
		case <-ctx.Done():
			return Event{}, ctx.Err()
		case ev, ok := <-ch:
			if !ok {
				return Event{}, context.Canceled
			}
			if !s.isTerminalEventType(ev.Type) {
				continue
			}
			return ev, nil
		}
	}
}

func isValidRequestID(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	if len(id) > 128 {
		return false
	}
	if !strings.HasPrefix(id, "req_") {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' {
			continue
		}
		if c >= '0' && c <= '9' {
			continue
		}
		if c == '_' {
			continue
		}
		return false
	}
	return true
}

func parseAskRequestFromHTTP(r *http.Request) (askRequest, error) {
	var ar askRequest
	switch r.Method {
	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			return askRequest{}, err
		}
		if len(body) == 0 {
			body = []byte(`{}`)
		}
		if err := json.Unmarshal(body, &ar); err != nil {
			return askRequest{}, err
		}
	case http.MethodGet:
		q := r.URL.Query()
		ar.Title = q.Get("title")
		ar.Body = q.Get("body")
		ar.MCD = q.Get("mcd")
		ar.ExpiresInSeconds, _ = strconv.Atoi(strings.TrimSpace(q.Get("expires_in_seconds")))
		ar.ServerChanActionLinks = parseBoolQuery(q.Get("serverchan_action_links"))
		ar.ServerChanActionMotion = parseBoolQuery(q.Get("serverchan_action_motion"))
	default:
		return askRequest{}, errors.New("method not allowed")
	}
	return ar, nil
}

func normalizeAskRequest(ar *askRequest) (int, error) {
	ar.Title = strings.TrimSpace(ar.Title)
	ar.Body = strings.TrimSpace(ar.Body)
	ar.MCD = strings.TrimSpace(ar.MCD)
	if ar.Title == "" {
		ar.Title = "Ask4Me"
	}
	if ar.Body == "" {
		ar.Body = "Please respond."
	}
	if ar.MCD == "" && (ar.JsonForms == nil || len(bytes.TrimSpace(ar.JsonForms.Schema)) == 0) {
		ar.MCD = ":::buttons\n- [OK](ok)\n:::"
	}
	if ar.JsonForms != nil && len(bytes.TrimSpace(ar.JsonForms.Schema)) > 0 {
		var v any
		if err := json.Unmarshal(ar.JsonForms.Schema, &v); err != nil {
			return 0, errors.New("invalid jsonforms.schema")
		}
		if _, ok := v.(map[string]any); !ok {
			return 0, errors.New("jsonforms.schema must be an object")
		}
		ar.JsonForms.SubmitLabel = strings.TrimSpace(ar.JsonForms.SubmitLabel)
		if ar.JsonForms.SubmitLabel == "" {
			ar.JsonForms.SubmitLabel = "Submit"
		}
		ar.JsonForms.Renderer = strings.TrimSpace(ar.JsonForms.Renderer)
		if ar.JsonForms.Renderer == "" {
			ar.JsonForms.Renderer = "vanilla"
		}
	}
	for i, am := range ar.ActionMotion {
		if _, err := buildActionMotionHref(am); err != nil {
			return 0, fmt.Errorf("invalid action_motion[%d]: %w", i, err)
		}
	}
	expiresIn := ar.ExpiresInSeconds
	if expiresIn <= 0 {
		expiresIn = 0
	}
	return expiresIn, nil
}

func (s *server) createAskWithRequestID(ctx context.Context, requestID string, ar askRequest, t tenant, ip string, sendTo http.ResponseWriter) (askRequest, time.Time, string, string, error) {
	expiresIn, err := normalizeAskRequest(&ar)
	if err != nil {
		return askRequest{}, time.Time{}, "", "", err
	}
	if expiresIn <= 0 {
		expiresIn = s.cfg.DefaultExpiresInSeconds
	}
	if s.cfg.MultiUser.Enabled && t.Quota.MaxExpiresInSeconds > 0 && expiresIn > t.Quota.MaxExpiresInSeconds {
		expiresIn = t.Quota.MaxExpiresInSeconds
	}
	expiresAt := time.Now().Add(time.Duration(expiresIn) * time.Second)

	var schemaJSON, uiSchemaJSON, dataJSON, submitLabel, renderer sql.NullString
	if ar.JsonForms != nil && len(bytes.TrimSpace(ar.JsonForms.Schema)) > 0 {
		schemaJSON = sql.NullString{String: string(bytes.TrimSpace(ar.JsonForms.Schema)), Valid: true}
		if len(bytes.TrimSpace(ar.JsonForms.UISchema)) > 0 {
			uiSchemaJSON = sql.NullString{String: string(bytes.TrimSpace(ar.JsonForms.UISchema)), Valid: true}
		}
		if len(bytes.TrimSpace(ar.JsonForms.Data)) > 0 {
			dataJSON = sql.NullString{String: string(bytes.TrimSpace(ar.JsonForms.Data)), Valid: true}
		}
		if strings.TrimSpace(ar.JsonForms.SubmitLabel) != "" {
			submitLabel = sql.NullString{String: strings.TrimSpace(ar.JsonForms.SubmitLabel), Valid: true}
		}
		if strings.TrimSpace(ar.JsonForms.Renderer) != "" {
			renderer = sql.NullString{String: strings.TrimSpace(ar.JsonForms.Renderer), Valid: true}
		}
	}

	apiKeyHash := ""
	clientIPValue := ""
	if s.cfg.MultiUser.Enabled {
		apiKeyHash = t.KeyHash
		clientIPValue = ip
	}
	e2eeEnabled := ar.E2EE != nil && ar.E2EE.Enabled
	e2eeSalt := ""
	e2eeIterations := 0
	e2eeAnswers := false
	if e2eeEnabled {
		e2eeSalt = ar.E2EE.Salt
		e2eeIterations = ar.E2EE.Iterations
		e2eeAnswers = s.e2eeAnswers(ar)
	}
	if err := s.db.createRequest(ctx, requestID, ar.Title, ar.Body, ar.MCD, "created", expiresAt, schemaJSON, uiSchemaJSON, dataJSON, submitLabel, renderer, apiKeyHash, clientIPValue, e2eeEnabled, e2eeSalt, e2eeIterations, e2eeAnswers); err != nil {
		return askRequest{}, time.Time{}, "", "", err
	}

	tokenPlain := genToken()
	tokenHash := sha256Hex(tokenPlain)
	if err := s.db.insertToken(ctx, requestID, tokenHash, expiresAt); err != nil {
		return askRequest{}, time.Time{}, "", "", err
	}

	interactionURL := s.makeInteractionURL(requestID, tokenPlain)
	evData := map[string]any{
		"interaction_url": interactionURL,
		"expires_at":      expiresAt.UTC().Format(time.RFC3339),
	}
	if e2eeEnabled {
		evData["e2ee"] = map[string]any{
			"enabled":    true,
			"salt":       e2eeSalt,
			"iterations": e2eeIterations,
			"answers":    e2eeAnswers,
		}
	}
	ev := s.mustNewEvent(ctx, requestID, "request.created", evData)

	if sendTo != nil {
		if err := s.persistAndSendEvent(ctx, sendTo, ev); err != nil {
			return askRequest{}, time.Time{}, "", "", err
		}
	} else {
		_ = s.persistTerminalAware(ctx, ev)
	}

	return ar, expiresAt, interactionURL, ev.ID, nil
}

func (s *server) preflightAsk(r *http.Request, t tenant, ip string) (askRequest, notifyChannel, error) {
	ar, err := parseAskRequestFromHTTP(r)
	if err != nil {
		if err.Error() == "method not allowed" {
			return askRequest{}, notifyChannel{}, &askHTTPError{Status: http.StatusMethodNotAllowed, Message: "method not allowed"}
		}
		return askRequest{}, notifyChannel{}, &askHTTPError{Status: http.StatusBadRequest, Message: "bad request"}
	}
	if err := s.normalizeE2EE(&ar); err != nil {
		return askRequest{}, notifyChannel{}, &askHTTPError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	ch, err := s.resolveNotifyChannel(ar)
	if err != nil {
		return askRequest{}, notifyChannel{}, &askHTTPError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	if err := s.checkCreateQuota(r.Context(), t, ip); err != nil {
		return askRequest{}, notifyChannel{}, err
	}
	return ar, ch, nil
}

func writeAskPreflightError(w http.ResponseWriter, err error) {
	var he *askHTTPError
	if errors.As(err, &he) {
		http.Error(w, he.Message, he.Status)
		return
	}
	var qe *quotaError
	if errors.As(err, &qe) {
		writeAskError(w, err)
		return
	}
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func writeCreateAskError(w http.ResponseWriter, err error) {
	if err != nil && strings.Contains(err.Error(), "jsonforms") {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Error(w, "failed to create request", http.StatusInternalServerError)
}

func (s *server) handleAskJSON(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, _ := tenantFromContext(ctx)
	ip := clientIP(r, s.cfg.MultiUser.Limits.TrustProxy)
	requestID := strings.TrimSpace(r.URL.Query().Get("request_id"))
	if requestID != "" && !isValidRequestID(requestID) {
		http.Error(w, "invalid request_id", http.StatusBadRequest)
		return
	}
	if requestID == "" {
		requestID = genID("req_")
		ar, ch, err := s.preflightAsk(r, t, ip)
		if err != nil {
			writeAskPreflightError(w, err)
			return
		}
		ar2, expiresAt, interactionURL, _, err := s.createAskWithRequestID(ctx, requestID, ar, t, ip, nil)
		if err != nil {
			writeCreateAskError(w, err)
			return
		}

		go s.sendNotification(context.Background(), requestID, ar2, interactionURL, ch)
		go s.expireLoop(context.Background(), requestID, expiresAt)

		tev, err := s.waitTerminalEvent(ctx, requestID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		s.writeAskWaitResponse(w, requestID, tev)
		return
	}

	status, _, owner, err := s.db.getRequestStatusOwner(ctx, requestID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if !s.cfg.MultiUser.Enabled {
				if tev, ok := s.hub.getTerminal(requestID); ok {
					s.writeAskWaitResponse(w, requestID, tev)
					return
				}
			}
			ar, ch, err := s.preflightAsk(r, t, ip)
			if err != nil {
				writeAskPreflightError(w, err)
				return
			}
			ar2, expiresAt, interactionURL, _, err := s.createAskWithRequestID(ctx, requestID, ar, t, ip, nil)
			if err != nil {
				writeCreateAskError(w, err)
				return
			}
			go s.sendNotification(context.Background(), requestID, ar2, interactionURL, ch)
			go s.expireLoop(context.Background(), requestID, expiresAt)

			tev, err := s.waitTerminalEvent(ctx, requestID)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			s.writeAskWaitResponse(w, requestID, tev)
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !s.canAccessRequest(t, owner) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	if status == "submitted" || status == "expired" || status == "notify_failed" {
		if tev, ok := s.hub.getTerminal(requestID); ok {
			s.writeAskWaitResponse(w, requestID, tev)
			return
		}
		if tev, ok, err := s.getTerminalEventFromDB(ctx, requestID); err == nil && ok {
			s.writeAskWaitResponse(w, requestID, tev)
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	tev, err := s.waitTerminalEvent(ctx, requestID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.writeAskWaitResponse(w, requestID, tev)
}

func (s *server) handleAskSSE(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, _ := tenantFromContext(ctx)
	ip := clientIP(r, s.cfg.MultiUser.Limits.TrustProxy)
	requestID := strings.TrimSpace(r.URL.Query().Get("request_id"))
	lastEventID := strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	if requestID != "" && !isValidRequestID(requestID) {
		http.Error(w, "invalid request_id", http.StatusBadRequest)
		return
	}

	if requestID == "" {
		requestID = genID("req_")
		ar, ch, err := s.preflightAsk(r, t, ip)
		if err != nil {
			writeAskPreflightError(w, err)
			return
		}

		sseInit(w)
		w.Header().Set("X-Ask4Me-Request-Id", requestID)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}

		ar2, expiresAt, interactionURL, firstEventID, err := s.createAskWithRequestID(ctx, requestID, ar, t, ip, w)
		if err != nil {
			writeCreateAskError(w, err)
			return
		}

		go s.sendNotification(context.Background(), requestID, ar2, interactionURL, ch)
		go s.expireLoop(context.Background(), requestID, expiresAt)

		s.streamUntilDone(ctx, w, requestID, firstEventID)
		return
	}

	status, _, owner, err := s.db.getRequestStatusOwner(ctx, requestID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		if !s.cfg.MultiUser.Enabled {
			if tev, ok := s.hub.getTerminal(requestID); ok {
				sseInit(w)
				w.Header().Set("X-Ask4Me-Request-Id", requestID)
				_ = s.sendEvent(w, tev)
				s.sendDone(w)
				return
			}
		}

		ar, ch, err := s.preflightAsk(r, t, ip)
		if err != nil {
			writeAskPreflightError(w, err)
			return
		}

		sseInit(w)
		w.Header().Set("X-Ask4Me-Request-Id", requestID)
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}

		ar2, expiresAt, interactionURL, firstEventID, err := s.createAskWithRequestID(ctx, requestID, ar, t, ip, w)
		if err != nil {
			writeCreateAskError(w, err)
			return
		}
		go s.sendNotification(context.Background(), requestID, ar2, interactionURL, ch)
		go s.expireLoop(context.Background(), requestID, expiresAt)

		s.streamUntilDone(ctx, w, requestID, firstEventID)
		return
	}

	if !s.canAccessRequest(t, owner) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	sseInit(w)
	w.Header().Set("X-Ask4Me-Request-Id", requestID)
	fl, _ := w.(http.Flusher)
	if fl != nil {
		fl.Flush()
	}

	s.replayEvents(ctx, w, requestID, lastEventID)
	if status == "submitted" || status == "expired" {
		s.sendDone(w)
		return
	}

	s.streamUntilDone(ctx, w, requestID, lastEventID)
}

func sseInit(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
}

func (s *server) makeInteractionURL(requestID, tokenPlain string) string {
	base := strings.TrimRight(s.cfg.BaseURL, "/")
	return fmt.Sprintf("%s/r/%s/?k=%s", base, url.PathEscape(requestID), url.QueryEscape(tokenPlain))
}

func (s *server) mustNewEvent(ctx context.Context, requestID, typ string, data any) Event {
	evID := genID("evt_")
	b, _ := json.Marshal(data)
	return Event{
		ID:        evID,
		Type:      typ,
		Time:      time.Now().UTC().Format(time.RFC3339),
		RequestID: requestID,
		Data:      json.RawMessage(b),
	}
}

func (s *server) persistAndSendEvent(ctx context.Context, w http.ResponseWriter, ev Event) error {
	payload, err := json.Marshal(ev.Data)
	if err != nil {
		return err
	}
	if err := s.db.insertEvent(ctx, ev.RequestID, ev.ID, ev.Type, payload); err != nil {
		return err
	}
	s.hub.publish(ev)
	return s.sendEvent(w, ev)
}

func (s *server) sendEvent(w http.ResponseWriter, ev Event) error {
	ev.Time = time.Now().UTC().Format(time.RFC3339)
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "data: ")
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "\n\n")
	if err != nil {
		return err
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	return nil
}

func (s *server) sendDone(w http.ResponseWriter) {
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func (s *server) replayEvents(ctx context.Context, w http.ResponseWriter, requestID, afterEventID string) {
	evs, err := s.db.listEvents(ctx, requestID, afterEventID)
	if err != nil {
		return
	}
	for _, ev := range evs {
		ev.Time = time.Now().UTC().Format(time.RFC3339)
		_ = s.sendEvent(w, ev)
	}
}

func (s *server) streamUntilDone(ctx context.Context, w http.ResponseWriter, requestID, lastEventID string) {
	ch, unsub := s.hub.subscribe(requestID)
	defer unsub()

	seen := map[string]struct{}{}
	if strings.TrimSpace(lastEventID) != "" {
		seen[lastEventID] = struct{}{}
	}
	evs, err := s.db.listEvents(ctx, requestID, lastEventID)
	if err == nil && len(evs) > 0 {
		for _, ev := range evs {
			seen[ev.ID] = struct{}{}
			lastEventID = ev.ID
			_ = s.sendEvent(w, ev)
			if s.isTerminalEventType(ev.Type) {
				s.sendDone(w)
				return
			}
		}
	}

	hb := time.NewTicker(time.Duration(s.cfg.SSEHeartbeatIntervalSeconds) * time.Second)
	defer hb.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-hb.C:
			ev := Event{
				ID:        "",
				Type:      "heartbeat",
				Time:      time.Now().UTC().Format(time.RFC3339),
				RequestID: requestID,
				Data:      json.RawMessage([]byte(`{}`)),
			}
			_ = s.sendEvent(w, ev)
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.ID != "" {
				if _, ok := seen[ev.ID]; ok {
					continue
				}
				seen[ev.ID] = struct{}{}
			}
			if lastEventID != "" && ev.ID == lastEventID {
				continue
			}
			if err := s.sendEvent(w, ev); err != nil {
				return
			}
			lastEventID = ev.ID
			if s.isTerminalEventType(ev.Type) {
				s.sendDone(w)
				return
			}
		}
	}
}

func normalizeAppriseURL(s string) string {
	v := strings.TrimSpace(s)
	low := strings.ToLower(v)
	if strings.HasPrefix(low, "serverchan://") {
		return "schan://" + v[len("serverchan://"):]
	}
	return v
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\"'\"'`) + "'"
}

func formatShellCommand(bin string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, shellQuote(bin))
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func (s *server) sendNotification(ctx context.Context, requestID string, ar askRequest, interactionURL string, ch notifyChannel) {
	msg := s.notificationBody(ar)
	title := s.notificationTitle(ar)

	sendkey := strings.TrimSpace(ch.ServerChanSendKey)
	if sendkey != "" {
		msg = s.buildServerChanMessage(ar, interactionURL, sendkey)

		sender := s.sendServerChan
		if sender == nil {
			sender = serverchan_sdk.ScSend
		}
		resp, err := sender(sendkey, title, msg, &serverchan_sdk.ScSendOptions{
			Tags: "ask4me",
		})
		if err != nil {
			ev := s.mustNewEvent(ctx, requestID, "notify.failed", map[string]any{
				"channel": "serverchan",
				"error":   s.redactNotifyText(err.Error(), ch),
			})
			_ = s.persistTerminalAware(ctx, ev)
			s.hub.setTerminal(ev)
			_ = s.db.updateRequestStatus(ctx, requestID, "notify_failed")
			return
		}
		if resp != nil && resp.Code != 0 {
			output, _ := json.Marshal(resp)
			data := map[string]any{
				"channel": "serverchan",
				"error":   s.redactNotifyText(fmt.Sprintf("serverchan code %d: %s", resp.Code, resp.Message), ch),
			}
			if !s.cfg.MultiUser.Enabled {
				data["output"] = truncate(string(output), 2000)
			}
			ev := s.mustNewEvent(ctx, requestID, "notify.failed", data)
			_ = s.persistTerminalAware(ctx, ev)
			s.hub.setTerminal(ev)
			_ = s.db.updateRequestStatus(ctx, requestID, "notify_failed")
			return
		}

		ev := s.mustNewEvent(ctx, requestID, "notify.sent", map[string]any{
			"channel": "serverchan",
		})
		_ = s.persistTerminalAware(ctx, ev)
		_ = s.db.updateRequestStatus(ctx, requestID, "delivered")
		return
	}

	if interactionURL != "" {
		msg = msg + "\n\n" + fmt.Sprintf("[%s](<%s>)", interactionURL, interactionURL)
	}

	if len(ch.AppriseURLs) == 0 {
		ev := s.mustNewEvent(ctx, requestID, "notify.failed", map[string]any{
			"error": "no serverchan_sendkey or apprise_urls configured",
		})
		_ = s.persistTerminalAware(ctx, ev)
		s.hub.setTerminal(ev)
		_ = s.db.updateRequestStatus(ctx, requestID, "notify_failed")
		return
	}

	args := []string{"-vv", "--title", title, "--body", msg}
	for _, u := range ch.AppriseURLs {
		if v := normalizeAppriseURL(u); v != "" {
			args = append(args, v)
		}
	}
	cmdlineSh := formatShellCommand(s.cfg.AppriseBin, args)

	cmd := exec.CommandContext(ctx, s.cfg.AppriseBin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		data := map[string]any{
			"channel": "apprise",
			"error":   s.redactNotifyText(err.Error(), ch),
		}
		if s.cfg.MultiUser.Enabled {
			data["redacted"] = true
		} else {
			data["command"] = cmdlineSh
			data["command_sh"] = cmdlineSh
			data["command_args"] = args
			data["output"] = truncate(string(out), 2000)
		}
		ev := s.mustNewEvent(ctx, requestID, "notify.failed", data)
		_ = s.persistTerminalAware(ctx, ev)
		s.hub.setTerminal(ev)
		_ = s.db.updateRequestStatus(ctx, requestID, "notify_failed")
		return
	}

	data := map[string]any{
		"channel": "apprise",
	}
	if !s.cfg.MultiUser.Enabled {
		data["command"] = cmdlineSh
		data["command_sh"] = cmdlineSh
		data["command_args"] = args
	}
	ev := s.mustNewEvent(ctx, requestID, "notify.sent", data)
	_ = s.persistTerminalAware(ctx, ev)
	_ = s.db.updateRequestStatus(ctx, requestID, "delivered")
}

func makeServerChanActionLink(interactionURL, actionValue string) (string, bool) {
	u, err := url.Parse(interactionURL)
	if err != nil || u.Host == "" {
		return "", false
	}
	if strings.ToLower(strings.TrimSpace(u.Scheme)) != "https" {
		return "", false
	}

	tokenPlain := u.Query().Get("k")
	if strings.TrimSpace(tokenPlain) == "" {
		return "", false
	}

	p := strings.TrimSuffix(u.Path, "/")
	u.Path = p + "/submit"
	u.RawPath = ""
	q := url.Values{}
	q.Set("k", tokenPlain)
	q.Set("action", actionValue)
	q.Set("callback", "1")
	u.RawQuery = q.Encode()
	u.Fragment = ""
	u.Scheme = "sccallback"
	u.User = nil
	return u.String(), true
}

func sanitizeMarkdownLinkTitle(s string) string {
	v := strings.ReplaceAll(s, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	v = strings.ReplaceAll(v, `"`, `'`)
	return strings.TrimSpace(v)
}

func escapeMarkdownLinkText(s string) string {
	v := strings.ReplaceAll(s, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	v = strings.ReplaceAll(v, "]", `\]`)
	return strings.TrimSpace(v)
}

func (s *server) persistTerminalAware(ctx context.Context, ev Event) error {
	payload, err := json.Marshal(ev.Data)
	if err != nil {
		return err
	}
	if err := s.db.insertEvent(ctx, ev.RequestID, ev.ID, ev.Type, payload); err != nil {
		return err
	}
	s.hub.publish(ev)
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (s *server) expireLoop(ctx context.Context, requestID string, expiresAt time.Time) {
	timer := time.NewTimer(time.Until(expiresAt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		has, err := s.db.hasAnswer(ctx, requestID)
		if err != nil || has {
			return
		}
		_ = s.db.updateRequestStatus(ctx, requestID, "expired")
		ev := s.mustNewEvent(ctx, requestID, "request.expired", map[string]any{})
		_ = s.persistTerminalAware(ctx, ev)
		s.hub.setTerminal(ev)
	}
}

func (s *server) handleUser(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/r/")
	parts := strings.SplitN(path, "/", 2)
	requestID := parts[0]
	if requestID == "" {
		http.NotFound(w, r)
		return
	}
	tokenPlain := r.URL.Query().Get("k")
	if tokenPlain == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}
	tokenHash := sha256Hex(tokenPlain)
	ok, err := s.db.verifyToken(r.Context(), requestID, tokenHash)
	if err != nil || !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	status, expiresAtUnix, err := s.db.getRequestStatus(r.Context(), requestID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if time.Now().Unix() > expiresAtUnix {
		http.Error(w, "expired", http.StatusGone)
		return
	}

	if len(parts) == 2 && parts[1] == "spec" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var schemaJSON, uiSchemaJSON, dataJSON, submitLabel, renderer sql.NullString
		err = s.db.db.QueryRowContext(
			r.Context(),
			`SELECT jsonforms_schema_json, jsonforms_uischema_json, jsonforms_data_json, jsonforms_submit_label, jsonforms_renderer FROM requests WHERE request_id=?`,
			requestID,
		).Scan(&schemaJSON, &uiSchemaJSON, &dataJSON, &submitLabel, &renderer)
		if err != nil || !schemaJSON.Valid || strings.TrimSpace(schemaJSON.String) == "" {
			http.NotFound(w, r)
			return
		}

		type jsonformsSpecResponse struct {
			Schema      json.RawMessage `json:"schema"`
			UISchema    json.RawMessage `json:"uischema,omitempty"`
			Data        json.RawMessage `json:"data,omitempty"`
			SubmitLabel string          `json:"submit_label,omitempty"`
			Renderer    string          `json:"renderer,omitempty"`
		}

		resp := jsonformsSpecResponse{
			Schema: json.RawMessage(schemaJSON.String),
		}
		if uiSchemaJSON.Valid && strings.TrimSpace(uiSchemaJSON.String) != "" {
			resp.UISchema = json.RawMessage(uiSchemaJSON.String)
		}
		if dataJSON.Valid && strings.TrimSpace(dataJSON.String) != "" {
			resp.Data = json.RawMessage(dataJSON.String)
		}
		if submitLabel.Valid {
			resp.SubmitLabel = submitLabel.String
		}
		if renderer.Valid {
			resp.Renderer = renderer.String
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	if len(parts) == 2 && parts[1] == "submit" {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		callbackMode := parseBoolQuery(r.URL.Query().Get("callback"))
		if status == "submitted" || status == "expired" {
			if callbackMode {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				if status == "expired" {
					w.WriteHeader(http.StatusGone)
					_, _ = io.WriteString(w, "Expired.")
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "Already submitted.")
				return
			}
			http.Redirect(w, r, "./?k="+url.QueryEscape(tokenPlain), http.StatusSeeOther)
			return
		}
		if err := r.ParseForm(); err != nil {
			if callbackMode {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		action := strings.TrimSpace(r.FormValue("action"))
		text := strings.TrimSpace(r.FormValue("text"))
		payloadJSON := strings.TrimSpace(r.FormValue("payload_json"))
		var payload any
		if payloadJSON != "" {
			if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
				http.Error(w, "invalid payload_json", http.StatusBadRequest)
				return
			}
		}
		if action == "" && text == "" && payloadJSON == "" {
			http.Error(w, "empty submission", http.StatusBadRequest)
			return
		}
		var payloadToStore sql.NullString
		if payloadJSON != "" {
			payloadToStore = sql.NullString{String: payloadJSON, Valid: true}
		}
		if err := s.db.insertAnswer(r.Context(), requestID, action, text, payloadToStore); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				if callbackMode {
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
					w.WriteHeader(http.StatusConflict)
					_, _ = io.WriteString(w, "Already submitted.")
					return
				}
				http.Redirect(w, r, "./?k="+url.QueryEscape(tokenPlain), http.StatusSeeOther)
				return
			}
			http.Error(w, "failed", http.StatusInternalServerError)
			return
		}
		_ = s.db.markTokenUsed(r.Context(), requestID, tokenHash)
		_ = s.db.updateRequestStatus(r.Context(), requestID, "submitted")
		data := map[string]any{
			"action": action,
			"text":   text,
		}
		if payloadJSON != "" {
			data["payload"] = payload
		}
		ev := s.mustNewEvent(r.Context(), requestID, "user.submitted", data)
		_ = s.persistTerminalAware(r.Context(), ev)
		s.hub.setTerminal(ev)
		if callbackMode {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if action != "" {
				_, _ = io.WriteString(w, "Submitted: action="+truncate(action, 200))
				return
			}
			if text != "" {
				_, _ = io.WriteString(w, "Submitted: text="+truncate(text, 200))
				return
			}
			_, _ = io.WriteString(w, "Submitted.")
			return
		}
		http.Redirect(w, r, "./?k="+url.QueryEscape(tokenPlain), http.StatusSeeOther)
		return
	}

	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var title, body, mcd string
	var schemaJSON, e2eeSalt sql.NullString
	var e2eeEnabled, e2eeIterations, e2eeAnswers int
	err = s.db.db.QueryRowContext(
		r.Context(),
		`SELECT title, body, mcd, jsonforms_schema_json, e2ee_enabled, e2ee_salt, e2ee_iterations, e2ee_answers FROM requests WHERE request_id=?`,
		requestID,
	).Scan(&title, &body, &mcd, &schemaJSON, &e2eeEnabled, &e2eeSalt, &e2eeIterations, &e2eeAnswers)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	useJSONForms := schemaJSON.Valid && strings.TrimSpace(schemaJSON.String) != ""
	var spec mcdSpec
	if !useJSONForms {
		spec = parseMCD(mcd)
	}
	done := status == "submitted" || status == "expired"

	if status != "submitted" && status != "expired" {
		ev := s.mustNewEvent(r.Context(), requestID, "user.page_loaded", map[string]any{})
		_ = s.persistTerminalAware(r.Context(), ev)
	}

	data := htmlData{
		Title:          title,
		Body:           body,
		Buttons:        spec.Buttons,
		Input:          spec.Input,
		Done:           done,
		Token:          tokenPlain,
		RequestID:      requestID,
		JsonForms:      useJSONForms,
		E2EE:           e2eeEnabled != 0,
		E2EESalt:       e2eeSalt.String,
		E2EEIterations: e2eeIterations,
		E2EEAnswers:    e2eeAnswers != 0,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = pageTpl.Execute(w, data)
}

func genID(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	s := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	s = strings.ToLower(s)
	return prefix + s
}

func genToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	const hex = "0123456789abcdef"
	out := make([]byte, 64)
	for i, v := range sum {
		out[i*2] = hex[v>>4]
		out[i*2+1] = hex[v&0x0f]
	}
	return string(out)
}

func loadConfigYAML(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, cfg.normalize()
}

func loadConfigFromDotenv(path string) (Config, error) {
	m, err := parseDotenvFile(path)
	if err != nil {
		return Config{}, err
	}
	for k, v := range m {
		_ = os.Setenv(k, v)
	}
	return loadConfigFromEnv()
}

// loadConfigFromEnv builds a Config purely from process environment variables.
// This is what the scratch/slim container uses: there is no shell entrypoint to
// materialize a .env file.
func loadConfigFromEnv() (Config, error) {
	cfg := Config{
		BaseURL:                     strings.TrimSpace(envFirst("ASK4ME_BASE_URL", "BASE_URL")),
		APIKey:                      strings.TrimSpace(envFirst("ASK4ME_API_KEY", "API_KEY")),
		ServerChanSendKey:           strings.TrimSpace(envFirst("ASK4ME_SERVERCHAN_SENDKEY", "SERVERCHAN_SENDKEY")),
		AppriseURLs:                 parseCSVStrings(envFirst("ASK4ME_APPRISE_URLS", "APPRISE_URLS")),
		AppriseBin:                  strings.TrimSpace(envFirst("ASK4ME_APPRISE_BIN", "APPRISE_BIN")),
		SQLitePath:                  strings.TrimSpace(envFirst("ASK4ME_SQLITE_PATH", "SQLITE_PATH")),
		DefaultExpiresInSeconds:     parseEnvInt(envFirst("ASK4ME_DEFAULT_EXPIRES_IN_SECONDS", "DEFAULT_EXPIRES_IN_SECONDS")),
		SSEHeartbeatIntervalSeconds: parseEnvInt(envFirst("ASK4ME_SSE_HEARTBEAT_INTERVAL_SECONDS", "SSE_HEARTBEAT_INTERVAL_SECONDS")),
		ListenAddr:                  strings.TrimSpace(envFirst("ASK4ME_LISTEN_ADDR", "LISTEN_ADDR")),
		TerminalCacheSeconds:        parseEnvInt(envFirst("ASK4ME_TERMINAL_CACHE_SECONDS", "TERMINAL_CACHE_SECONDS")),
	}
	cfg.MultiUser = MultiUserConfig{
		Enabled: parseEnvBool(envFirst("ASK4ME_MULTI_USER_ENABLED", "MULTI_USER_ENABLED")),
		Auth: MultiUserAuthConfig{
			Mode:        strings.TrimSpace(envFirst("ASK4ME_MULTI_USER_MODE", "MULTI_USER_MODE")),
			InviteCodes: parseCSVStrings(envFirst("ASK4ME_MULTI_USER_INVITE_CODES", "MULTI_USER_INVITE_CODES")),
		},
		Defaults: MultiUserDefaultsConfig{
			RequestsPerDay:      parseEnvInt(envFirst("ASK4ME_MULTI_USER_REQUESTS_PER_DAY", "MULTI_USER_REQUESTS_PER_DAY")),
			MaxPending:          parseEnvInt(envFirst("ASK4ME_MULTI_USER_MAX_PENDING", "MULTI_USER_MAX_PENDING")),
			MaxExpiresInSeconds: parseEnvInt(envFirst("ASK4ME_MULTI_USER_MAX_EXPIRES_IN_SECONDS", "MULTI_USER_MAX_EXPIRES_IN_SECONDS")),
		},
		Limits: MultiUserLimitsConfig{
			PerIPRequestsPerHour: parseEnvInt(envFirst("ASK4ME_MULTI_USER_PER_IP_REQUESTS_PER_HOUR", "MULTI_USER_PER_IP_REQUESTS_PER_HOUR")),
			PerIPNewKeysPerDay:   parseEnvInt(envFirst("ASK4ME_MULTI_USER_PER_IP_NEW_KEYS_PER_DAY", "MULTI_USER_PER_IP_NEW_KEYS_PER_DAY")),
			GlobalRequestsPerDay: parseEnvInt(envFirst("ASK4ME_MULTI_USER_GLOBAL_REQUESTS_PER_DAY", "MULTI_USER_GLOBAL_REQUESTS_PER_DAY")),
			TrustProxy:           parseEnvBool(envFirst("ASK4ME_MULTI_USER_TRUST_PROXY", "MULTI_USER_TRUST_PROXY")),
		},
		AllowedAppriseSchemes: parseCSVStrings(envFirst("ASK4ME_ALLOWED_APPRISE_SCHEMES", "ALLOWED_APPRISE_SCHEMES")),
	}
	for _, key := range parseCSVStrings(envFirst("ASK4ME_MULTI_USER_KEYS", "MULTI_USER_KEYS")) {
		cfg.MultiUser.Auth.Keys = append(cfg.MultiUser.Auth.Keys, MultiUserKeyConfig{Key: key})
	}
	cfg.E2EE = E2EEConfig{
		Enabled:               parseEnvBool(envFirst("ASK4ME_E2EE_ENABLED", "E2EE_ENABLED")),
		KDFIterations:         parseEnvInt(envFirst("ASK4ME_E2EE_KDF_ITERATIONS", "E2EE_KDF_ITERATIONS")),
		EncryptAnswersDefault: parseEnvBoolPtr(envFirst("ASK4ME_E2EE_ENCRYPT_ANSWERS_DEFAULT", "E2EE_ENCRYPT_ANSWERS_DEFAULT")),
	}
	if cfg.BaseURL == "" {
		return Config{}, errors.New("ASK4ME_BASE_URL is required")
	}
	return cfg, cfg.normalize()
}

func loadConfigAny(path string) (Config, error) {
	base := filepath.Base(path)
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".yaml", ".yml":
		return loadConfigYAML(path)
	case ".env":
		return loadConfigFromDotenv(path)
	default:
		if strings.HasPrefix(base, ".env") {
			return loadConfigFromDotenv(path)
		}
		cfg, err := loadConfigYAML(path)
		if err == nil {
			return cfg, nil
		}
		cfg2, err2 := loadConfigFromDotenv(path)
		if err2 == nil {
			return cfg2, nil
		}
		return Config{}, fmt.Errorf("unrecognized config file: yaml error: %v; dotenv error: %v", err, err2)
	}
}

func loadConfigAuto(configPath string) (Config, string, error) {
	if strings.TrimSpace(configPath) != "" {
		cfg, err := loadConfigAny(configPath)
		return cfg, configPath, err
	}

	if fileExists("./.env") {
		cfg, err := loadConfigFromDotenv("./.env")
		return cfg, "./.env", err
	}

	candidates := []string{
		"./ask4me.yaml",
		"./ask4me.yml",
		"./ask for me.yml",
		"./ask-for-me.yml",
		"./ask_for_me.yml",
	}
	if p, ok := findFirstExisting(candidates); ok {
		cfg, err := loadConfigYAML(p)
		return cfg, p, err
	}
	if cfg, err := loadConfigFromEnv(); err == nil {
		return cfg, "env", nil
	} else {
		return Config{}, "", fmt.Errorf("no config found: expected ./.env or ./ask4me.yaml, or ASK4ME_* environment variables (%v)", err)
	}
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func findFirstExisting(paths []string) (string, bool) {
	for _, p := range paths {
		if fileExists(p) {
			return p, true
		}
	}
	return "", false
}

func envFirst(keys ...string) string {
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			return v
		}
	}
	return ""
}

func parseEnvInt(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return v
}

func parseEnvBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "t", "true", "y", "yes", "on":
		return true
	default:
		return false
	}
}

func parseEnvBoolPtr(s string) *bool {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := parseEnvBool(s)
	return &v
}

func parseCSVStrings(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\n", ",")
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseDotenvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	m := make(map[string]string)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		k, v, ok, err := parseDotenvLine(line)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if !ok {
			continue
		}
		m[k] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return m, nil
}

func parseDotenvLine(line string) (key, value string, ok bool, err error) {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "\uFEFF")
	if s == "" || strings.HasPrefix(s, "#") {
		return "", "", false, nil
	}
	if strings.HasPrefix(s, "export ") {
		s = strings.TrimSpace(strings.TrimPrefix(s, "export "))
	}
	i := strings.IndexByte(s, '=')
	if i <= 0 {
		return "", "", false, fmt.Errorf("invalid dotenv line: %q", line)
	}
	key = strings.TrimSpace(s[:i])
	key = strings.TrimPrefix(key, "\uFEFF")
	value = strings.TrimSpace(s[i+1:])
	if key == "" {
		return "", "", false, fmt.Errorf("invalid dotenv line: %q", line)
	}
	if value == "" {
		return key, "", true, nil
	}

	if (strings.HasPrefix(value, `"`)) || (strings.HasPrefix(value, "'")) || (strings.HasPrefix(value, "`")) {
		if len(value) >= 2 && value[0] == value[len(value)-1] {
			switch value[0] {
			case '"':
				u, e := strconv.Unquote(value)
				if e != nil {
					return "", "", false, fmt.Errorf("invalid quoted value: %q", line)
				}
				return key, u, true, nil
			case '\'':
				return key, value[1 : len(value)-1], true, nil
			case '`':
				return key, value[1 : len(value)-1], true, nil
			}
		}
		return key, value, true, nil
	}

	if idx := strings.Index(value, " #"); idx >= 0 {
		value = strings.TrimSpace(value[:idx])
	}
	if idx := strings.Index(value, "\t#"); idx >= 0 {
		value = strings.TrimSpace(value[:idx])
	}
	return key, value, true, nil
}

func main() {
	var configPath string
	flag.StringVar(&configPath, "config", "", "config file path (.env or .yml/.yaml). If empty, auto-detect: .env then ask4me.yaml")
	flag.Parse()

	cfg, used, err := loadConfigAuto(configPath)
	if err != nil {
		if used != "" {
			fmt.Fprintf(os.Stderr, "load config (%s): %s\n", used, err.Error())
		} else {
			fmt.Fprintln(os.Stderr, err.Error())
		}
		os.Exit(1)
	}

	sqlitePath := cfg.SQLitePath
	if !filepath.IsAbs(sqlitePath) {
		if abs, err := filepath.Abs(sqlitePath); err == nil {
			sqlitePath = abs
		}
	}

	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	defer db.Close()

	db.SetMaxOpenConns(1)
	st, err := newStore(db)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}

	hub := newRuntimeHub(time.Duration(cfg.TerminalCacheSeconds) * time.Second)
	srv := &server{cfg: cfg, db: st, hub: hub}
	if err := srv.initTenants(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	if cfg.E2EE.Enabled {
		fmt.Fprintf(os.Stdout, "e2ee enabled (per-request opt-in): iterations=%d answers_default=%v\n",
			cfg.E2EE.KDFIterations, cfg.E2EE.encryptAnswersDefault())
	}
	if cfg.MultiUser.Enabled {
		if strings.TrimSpace(cfg.APIKey) != "" {
			fmt.Fprintln(os.Stderr, "warning: api_key is ignored in multi-user mode; add it to multi_user.auth.keys if you still need it")
		}
		fmt.Fprintf(os.Stdout, "multi-user enabled: mode=%s keys=%d invites=%d\n",
			cfg.MultiUser.Auth.Mode, len(cfg.MultiUser.Auth.Keys), len(cfg.MultiUser.Auth.InviteCodes))
	}

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(1)
	}
	fmt.Fprintf(os.Stdout, "listening on %s\n", ln.Addr().String())
	_ = httpSrv.Serve(ln)
}
