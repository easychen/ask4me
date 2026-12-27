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

var pageTpl = template.Must(template.New("page").Parse(`<!doctype html>
<html>
<head>
  <meta charset="utf-8"/>
  <meta name="viewport" content="width=device-width,initial-scale=1"/>
  <title>{{.Title}}</title>
  <style>
    body{font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;max-width:720px;margin:32px auto;padding:0 16px;}
    pre{white-space:pre-wrap;word-break:break-word;background:#f6f8fa;padding:12px;border-radius:8px;}
    .row{margin-top:16px;}
    button{padding:10px 14px;border-radius:10px;border:1px solid #d0d7de;background:#fff;cursor:pointer;margin:6px 6px 0 0;}
    button:hover{background:#f6f8fa;}
    button.btn-primary{background:#1f6feb;border-color:#1f6feb;color:#fff;}
    button.btn-primary:hover{background:#1a60d6;}
    button.btn-danger{background:#cf222e;border-color:#cf222e;color:#fff;}
    button.btn-danger:hover{background:#a40e26;}
    input[type="text"]{width:100%;padding:10px;border:1px solid #d0d7de;border-radius:10px;}
    #app label{display:block;margin:12px 0 6px;font-weight:600;}
    #app input,#app select,#app textarea{width:100%;padding:10px;border:1px solid #d0d7de;border-radius:10px;box-sizing:border-box;}
    #app input[type="checkbox"],#app input[type="radio"]{width:auto;padding:0;border-radius:0;}
    .ok{padding:12px;border:1px solid #2da44e;border-radius:10px;background:#dafbe1;}
    .err{padding:12px;border:1px solid #d1242f;border-radius:10px;background:#ffebe9;color:#24292f;}
    #e2ee-unlock{margin-top:16px;padding:14px;border:1px solid #d0d7de;border-radius:10px;background:#f6f8fa;}
    #e2ee-unlock input[type="password"]{width:100%;padding:10px;border:1px solid #d0d7de;border-radius:10px;box-sizing:border-box;}
    #e2ee-unlock .row{margin-top:10px;}
  </style>
</head>
<body>
  {{if .E2EE}}
  <div id="e2ee-unlock">
    <p style="margin-top:0">此消息已加密，请输入口令查看。</p>
    <div id="e2ee-err" class="err" style="display:none"></div>
    <input id="e2ee-password" type="password" autocomplete="off" placeholder="口令"/>
    <div class="row">
      <button id="e2ee-unlock-btn" type="button">解密</button>
    </div>
  </div>
  {{end}}

  {{if and .E2EE .Done}}
  <div class="ok" style="margin-top:16px">Submitted.</div>
  {{end}}

  <div id="secure" {{if .E2EE}}style="display:none"{{end}}>
    <h1>{{.Title}}</h1>
    <pre id="body">{{.Body}}</pre>

    {{if .Done}}
      {{if not .E2EE}}<div class="ok">Submitted.</div>{{end}}
      {{if .JsonForms}}
      <div class="row">
        <button type="button" onclick="window.close()">关闭窗口</button>
      </div>
      {{end}}
    {{else}}
      {{if .JsonForms}}
        <div class="row">
          <div id="app">Loading...</div>
          <div id="err" class="row" style="display:none"></div>
          <noscript>
            <div class="err">JavaScript is required to render this form.</div>
          </noscript>
          <form id="submitForm" method="post" action="./submit?k={{urlquery .Token}}">
            <input type="hidden" name="payload_json" id="payload_json" value=""/>
            <button id="submitBtn" type="submit">Submit</button>
          </form>
        </div>
      {{else}}
        {{if .Buttons}}
          <div class="row">
            {{range .Buttons}}
              <form method="post" style="display:inline" action="./submit?k={{urlquery $.Token}}">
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
              <div style="height:8px"></div>
              <input type="text" name="text" value=""/>
              <div style="height:10px"></div>
              <button type="submit">{{.Input.Submit}}</button>
            </form>
          </div>
        {{end}}
      {{end}}
    {{end}}
  </div>

  {{if .E2EE}}<script src="/static/e2ee.bundle.js"></script>{{end}}
  {{if .JsonForms}}<script src="/static/jsonforms.bundle.js"></script>{{end}}
  <script>
    (function () {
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

      function showUnlockError(message) {
        if (!UNLOCK_ERR) return;
        UNLOCK_ERR.className = "err";
        UNLOCK_ERR.textContent = message;
        UNLOCK_ERR.style.display = "block";
      }
      function clearUnlockError() {
        if (UNLOCK_ERR) UNLOCK_ERR.style.display = "none";
      }
      function reveal() {
        if (UNLOCK) UNLOCK.style.display = "none";
        if (SECURE) SECURE.style.display = "";
        var h1 = SECURE ? SECURE.querySelector("h1") : null;
        if (h1) document.title = h1.textContent;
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
      } else if (JSON_FORMS && !DONE) {
        mountJsonForms(null);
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
