package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	serverchan_sdk "github.com/easychen/serverchan-sdk-golang"
)

func TestServerChanSDKMaxResolveURL(t *testing.T) {
	u, err := serverchan_sdk.ResolveURL("scx-42-AbCdEfGhIjKlMnOpQrStUvWx")
	if err != nil {
		t.Fatalf("ResolveURL max failed: %v", err)
	}
	if u != "https://42.max.ft07.com/scx-42-AbCdEfGhIjKlMnOpQrStUvWx.send" {
		t.Fatalf("unexpected max url: %q", u)
	}

	if _, err := serverchan_sdk.ResolveURL("scx-invalid"); err == nil {
		t.Fatal("expected error for malformed scx- key")
	}

	sc3, err := serverchan_sdk.ResolveURL("sctp123tAbCdEf")
	if err != nil {
		t.Fatalf("ResolveURL sc3 failed: %v", err)
	}
	if sc3 != "https://123.push.ft07.com/send/sctp123tAbCdEf.send" {
		t.Fatalf("unexpected sc3 url: %q", sc3)
	}

	turbo, err := serverchan_sdk.ResolveURL("SCT123Txyz")
	if err != nil {
		t.Fatalf("ResolveURL turbo failed: %v", err)
	}
	if turbo != "https://sctapi.ftqq.com/SCT123Txyz.send" {
		t.Fatalf("unexpected turbo url: %q", turbo)
	}
}

func TestParseMCDExtendedButtonAttributes(t *testing.T) {
	mcd := strings.Join([]string{
		":::buttons",
		`- [OK](ok)`,
		`- [批准发布](approve) style="primary" icon="check" title="确认批准发布？"`,
		`- [回滚](rollback) style="danger" icon="externalLink" title="确认立即回滚？"`,
		`- [无效样式](other) style="neon" icon="not-in-whitelist"`,
		":::",
	}, "\n")

	spec := parseMCD(mcd)
	if len(spec.Buttons) != 4 {
		t.Fatalf("buttons len = %d, want 4", len(spec.Buttons))
	}

	if spec.Buttons[0].Label != "OK" || spec.Buttons[0].Value != "ok" || spec.Buttons[0].Style != "" || spec.Buttons[0].Icon != "" || spec.Buttons[0].Title != "" {
		t.Fatalf("btn[0] = %+v", spec.Buttons[0])
	}
	if spec.Buttons[1].Label != "批准发布" || spec.Buttons[1].Value != "approve" || spec.Buttons[1].Style != "primary" || spec.Buttons[1].Icon != "check" || spec.Buttons[1].Title != "确认批准发布？" {
		t.Fatalf("btn[1] = %+v", spec.Buttons[1])
	}
	if spec.Buttons[2].Style != "danger" || spec.Buttons[2].Icon != "external-link" || spec.Buttons[2].Title != "确认立即回滚？" {
		t.Fatalf("btn[2] = %+v", spec.Buttons[2])
	}
	if spec.Buttons[3].Style != "" || spec.Buttons[3].Icon != "" {
		t.Fatalf("btn[3] invalid style/icon should be cleared: %+v", spec.Buttons[3])
	}
}

func TestBuildActionMotionHrefProtocols(t *testing.T) {
	t.Run("sccall with placeholders and options", func(t *testing.T) {
		md, err := buildActionMotionMarkdown(actionMotionSpec{
			Kind:  "sccall",
			Label: "签收 [订单]",
			Host:  "https://api.example.com/",
			Path:  "order/sign",
			Query: map[string]string{
				"orderId": "123",
				"uid":     "{{{sc:user_id}}}",
				"name":    "{{{sc:user_name}}}",
			},
			Style: "danger",
			Icon:  "check",
			Title: "确认签收订单？",
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.HasPrefix(md, "[签收 (订单)](sccall://api.example.com/order/sign?") {
			t.Fatalf("unexpected md prefix: %s", md)
		}
		if !strings.Contains(md, "uid={{{sc:user_id}}}") || !strings.Contains(md, "name={{{sc:user_name}}}") {
			t.Fatalf("placeholders should not be percent-encoded: %s", md)
		}
		if !strings.Contains(md, "sc.button=1") || !strings.Contains(md, "sc.style=danger") || !strings.Contains(md, "sc.icon=check") || !strings.Contains(md, "sc.title=") {
			t.Fatalf("missing sc.* params: %s", md)
		}
	})

	t.Run("scopen with fallback market flags", func(t *testing.T) {
		href, err := buildActionMotionHref(actionMotionSpec{
			Kind:     "scopen",
			Label:    "打开商城",
			Package:  "com.example.shop",
			Extras:   map[string]string{"orderId": "999"},
			Fallback: "https://shop.example.com/orders/999",
			Market:   "1",
			Flags:    []string{"new_task", "clear_top"},
			Icon:     "externalLink",
			Style:    "default",
			Title:    "确认打开商城？",
			Confirm:  true,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		u, err := url.Parse(href)
		if err != nil {
			t.Fatalf("parse href: %v", err)
		}
		if u.Scheme != "scopen" || u.Host != "com.example.shop" {
			t.Fatalf("scheme/host = %s://%s", u.Scheme, u.Host)
		}
		q := u.Query()
		if q.Get("orderId") != "999" || q.Get("sc.button") != "1" || q.Get("sc.style") != "default" || q.Get("sc.icon") != "external-link" || q.Get("sc.fallback") != "https://shop.example.com/orders/999" || q.Get("sc.market") != "1" || q.Get("sc.flags") != "new_task,clear_top" || q.Get("sc.confirm") != "1" {
			t.Fatalf("unexpected query: %v", q)
		}
	})

	t.Run("https hash preserves signed query and existing anchor", func(t *testing.T) {
		href, err := buildActionMotionHref(actionMotionSpec{
			Kind:       "https",
			Label:      "下载账单",
			URL:        "https://cos.example.com/bill.pdf?sign=a+b%2Fc#sec-2",
			ParamPlace: "hash",
			Style:      "default",
			Icon:       "download",
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		wantPrefix := "https://cos.example.com/bill.pdf?sign=a+b%2Fc#sec-2&"
		if !strings.HasPrefix(href, wantPrefix) {
			t.Fatalf("href = %q, want prefix %q", href, wantPrefix)
		}
		if !strings.Contains(href, "sc.button=1") || !strings.Contains(href, "sc.style=default") || !strings.Contains(href, "sc.icon=download") {
			t.Fatalf("missing sc.* in hash: %q", href)
		}
	})

	t.Run("rejects private hosts, http, bad package, oversized title, sc. param", func(t *testing.T) {
		cases := []actionMotionSpec{
			{Kind: "sccall", Label: "A", Host: "127.0.0.1", Path: "/x"},
			{Kind: "sccall", Label: "A", Host: "192.168.1.1", Path: "/x"},
			{Kind: "sccall", Label: "A", Host: "localhost", Path: "/x"},
			{Kind: "sccall", Label: "A", Host: "http://api.example.com", Path: "/x"},
			{Kind: "sccall", Label: "A", Host: "api.example.com", Query: map[string]string{"sc.button": "0"}},
			{Kind: "sccall", Label: "A", Host: "api.example.com", Title: strings.Repeat("字", 31)},
			{Kind: "scopen", Label: "A", Package: "singleword"},
			{Kind: "scopen", Label: "A", Package: "com.example.app", Fallback: "http://example.com"},
			{Kind: "https", Label: "A", URL: "http://example.com/a"},
			{Kind: "https", Label: "A", URL: "https://10.0.0.1/a"},
		}
		for i, tc := range cases {
			if _, err := buildActionMotionHref(tc); err == nil {
				t.Fatalf("case %d (%+v): expected error, got nil", i, tc)
			}
		}
	})
}

func TestBuildServerChanMessageMaxVsSC3(t *testing.T) {
	s := &server{cfg: Config{BaseURL: "https://ask.example.com", APIKey: "k"}}
	interactionURL := "https://ask.example.com/r/req_123/?k=SECRETTOKEN"

	t.Run("Max key auto emits ActionMotion solo paragraphs and https hash button", func(t *testing.T) {
		ar := askRequest{
			Title:                 "发布审批",
			Body:                  "确认把 v2.0 发到生产？",
			MCD:                   ":::buttons\n- [批准](approve) style=\"primary\" icon=\"check\" title=\"确认批准？\"\n- [拒绝](reject) style=\"danger\" icon=\"zap\"\n:::",
			ServerChanActionLinks: true,
		}
		msg := s.buildServerChanMessage(ar, interactionURL, "scx-7-AbCdEfGhIjKlMnOpQrStUvWx")
		if strings.Contains(msg, "- [批准]") {
			t.Fatalf("Max ActionMotion must NOT use list items: %s", msg)
		}
		if strings.Contains(msg, `"批准"`) {
			t.Fatalf("Max ActionMotion must NOT use markdown link title: %s", msg)
		}
		if !strings.Contains(msg, "\n\n[批准](sccall://ask.example.com/r/req_123/submit?") {
			t.Fatalf("missing solo sccall primary button: %s", msg)
		}
		if !strings.Contains(msg, "sc.button=1") || !strings.Contains(msg, "sc.style=primary") || !strings.Contains(msg, "sc.icon=check") {
			t.Fatalf("missing ActionMotion params on first button: %s", msg)
		}
		if !strings.Contains(msg, "\n\n[拒绝](sccall://ask.example.com/r/req_123/submit?") || !strings.Contains(msg, "sc.style=danger") {
			t.Fatalf("missing danger second button: %s", msg)
		}
		// Bottom interaction URL should be a solo https #fragment button (default style because action buttons exist)
		wantInteract := "\n\n[打开交互页面](https://ask.example.com/r/req_123/?k=SECRETTOKEN#sc.button=1&sc.style=default&sc.icon=external-link)"
		if !strings.Contains(msg, wantInteract) {
			t.Fatalf("missing https hash button for interaction URL:\ngot:\n%s\nwant substring:\n%s", msg, wantInteract)
		}
	})

	t.Run("SC3 key with only serverchan_action_links keeps legacy sccallback list format", func(t *testing.T) {
		ar := askRequest{
			Title:                 "审批",
			Body:                  "请确认",
			MCD:                   ":::buttons\n- [OK](ok)\n:::",
			ServerChanActionLinks: true,
		}
		msg := s.buildServerChanMessage(ar, interactionURL, "sctp123tAbCdEf")
		if !strings.Contains(msg, `- [OK](sccallback://ask.example.com/r/req_123/submit?`) {
			t.Fatalf("SC3 should keep legacy sccallback list item: %s", msg)
		}
		if !strings.Contains(msg, `[https://ask.example.com/r/req_123/?k=SECRETTOKEN](<https://ask.example.com/r/req_123/?k=SECRETTOKEN>)`) {
			t.Fatalf("SC3 should keep plain interaction URL: %s", msg)
		}
	})

	t.Run("serverchan_action_motion=true forces ActionMotion even for legacy-takeover key", func(t *testing.T) {
		ar := askRequest{
			Title:                  "审批",
			Body:                   "请确认",
			MCD:                    ":::buttons\n- [OK](ok)\n:::",
			ServerChanActionMotion: true,
		}
		msg := s.buildServerChanMessage(ar, interactionURL, "sctp123tAbCdEf")
		if !strings.Contains(msg, "\n\n[OK](sccall://ask.example.com/r/req_123/submit?") {
			t.Fatalf("explicit serverchan_action_motion should emit sccall button: %s", msg)
		}
	})

	t.Run("Max key without action links still buttonizes https interaction URL as primary", func(t *testing.T) {
		ar := askRequest{
			Title: "填表",
			Body:  "请填写信息",
		}
		msg := s.buildServerChanMessage(ar, interactionURL, "scx-7-AbCdEfGhIjKlMnOpQrStUvWx")
		wantInteract := "\n\n[打开交互页面](https://ask.example.com/r/req_123/?k=SECRETTOKEN#sc.button=1&sc.style=primary&sc.icon=external-link)"
		if !strings.Contains(msg, wantInteract) {
			t.Fatalf("got:\n%s\nwant substring:\n%s", msg, wantInteract)
		}
	})

	t.Run("Extra action_motion buttons appended as solo paragraphs and skipped on E2EE", func(t *testing.T) {
		ar := askRequest{
			Title: "告警",
			Body:  "服务重启",
			ActionMotion: []actionMotionSpec{
				{Kind: "https", Label: "查看监控", URL: "https://monitor.example.com/d/1?org=1", ParamPlace: "hash", Style: "default", Icon: "globe"},
			},
		}
		msg := s.buildServerChanMessage(ar, interactionURL, "scx-7-AbCdEfGhIjKlMnOpQrStUvWx")
		if !strings.Contains(msg, "\n\n[查看监控](https://monitor.example.com/d/1?org=1#sc.button=1&sc.style=default&sc.icon=globe)") {
			t.Fatalf("missing extra action_motion button:\n%s", msg)
		}

		// E2EE active: extra action_motion must NOT leak plaintext; interaction button uses encrypted label
		sE2EE := &server{cfg: Config{BaseURL: "https://ask.example.com", APIKey: "k", E2EE: E2EEConfig{Enabled: true}}}
		arE2EE := askRequest{
			Title:        e2eeTestVectorToken,
			Body:         e2eeTestVectorToken,
			E2EE:         &e2eeSpec{Enabled: true, Salt: e2eeTestVectorSalt},
			ActionMotion: ar.ActionMotion,
		}
		msgE2EE := sE2EE.buildServerChanMessage(arE2EE, interactionURL, "scx-7-AbCdEfGhIjKlMnOpQrStUvWx")
		if strings.Contains(msgE2EE, "查看监控") || strings.Contains(msgE2EE, "monitor.example.com") {
			t.Fatalf("E2EE notification leaked action_motion plaintext: %s", msgE2EE)
		}
		if !strings.Contains(msgE2EE, "[打开加密页面](https://ask.example.com/r/req_123/?k=SECRETTOKEN#sc.button=1&sc.style=primary&sc.icon=external-link)") {
			t.Fatalf("E2EE Max notification should buttonize encrypted interaction link: %s", msgE2EE)
		}
	})
}

func TestNormalizeAskRequestValidatesActionMotion(t *testing.T) {
	ar := askRequest{
		Title: "Bad Action",
		Body:  "test",
		ActionMotion: []actionMotionSpec{
			{Kind: "sccall", Label: "内网", Host: "192.168.1.10", Path: "/x"},
		},
	}
	if _, err := normalizeAskRequest(&ar); err == nil {
		t.Fatal("expected normalizeAskRequest to reject private ActionMotion host")
	}

	reqBody, _ := json.Marshal(map[string]any{
		"title":                    "t",
		"body":                     "b",
		"serverchan_action_motion": true,
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/ask", bytes.NewReader(reqBody))
	parsed, err := parseAskRequestFromHTTP(req)
	if err != nil {
		t.Fatalf("parseAskRequestFromHTTP POST: %v", err)
	}
	if !parsed.ServerChanActionMotion {
		t.Fatal("expected ServerChanActionMotion=true from POST JSON")
	}

	getReq := httptest.NewRequest(http.MethodGet, "/v1/ask?title=t&serverchan_action_motion=1", nil)
	parsedGet, err := parseAskRequestFromHTTP(getReq)
	if err != nil {
		t.Fatalf("parseAskRequestFromHTTP GET: %v", err)
	}
	if !parsedGet.ServerChanActionMotion {
		t.Fatal("expected ServerChanActionMotion=true from GET query")
	}
}

func TestSendNotificationUsesInjectedSenderWithActionMotion(t *testing.T) {
	cfg := Config{BaseURL: "https://ask.example.com", APIKey: "k", SQLitePath: ":memory:"}
	if err := cfg.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	s := newTestServer(t, cfg)

	var gotKey, gotTitle, gotDesp string
	s.sendServerChan = func(sendkey, title, desp string, options *serverchan_sdk.ScSendOptions) (*serverchan_sdk.ScSendResponse, error) {
		gotKey, gotTitle, gotDesp = sendkey, title, desp
		return &serverchan_sdk.ScSendResponse{Code: 0, Message: "ok"}, nil
	}

	ar := askRequest{
		Title:                 "部署确认",
		Body:                  "是否发布？",
		MCD:                   ":::buttons\n- [确认](yes) style=\"primary\" icon=\"check\"\n:::",
		ServerChanActionLinks: true,
	}
	s.sendNotification(context.Background(), "req_test1", ar, "https://ask.example.com/r/req_test1/?k=TOK123", notifyChannel{
		ServerChanSendKey: "scx-9-AbCdEfGhIjKlMnOpQrStUvWx",
	})

	if gotKey != "scx-9-AbCdEfGhIjKlMnOpQrStUvWx" {
		t.Fatalf("gotKey = %q", gotKey)
	}
	if gotTitle != "部署确认" {
		t.Fatalf("gotTitle = %q", gotTitle)
	}
	if !strings.Contains(gotDesp, "[确认](sccall://ask.example.com/r/req_test1/submit?") {
		t.Fatalf("gotDesp missing ActionMotion button: %s", gotDesp)
	}
}

func TestJsonFormsInteractionButtonStaysPrimaryWithExtraActionMotion(t *testing.T) {
	s := &server{cfg: Config{BaseURL: "https://ask.example.com", APIKey: "k"}}
	ar := askRequest{
		Title:                  "复杂审批",
		Body:                   "请填表",
		ServerChanActionMotion: true,
		ActionMotion: []actionMotionSpec{
			{Kind: "https", Label: "查看日志", URL: "https://example.com/logs", ParamPlace: "hash", Style: "default"},
		},
	}
	ar.JsonForms = &struct {
		Schema      json.RawMessage `json:"schema"`
		UISchema    json.RawMessage `json:"uischema"`
		Data        json.RawMessage `json:"data"`
		SubmitLabel string          `json:"submit_label"`
		Renderer    string          `json:"renderer"`
	}{
		Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
	}
	msg := s.buildServerChanMessage(ar, "https://ask.example.com/r/req_jf/?k=TOK", "scx-1-AbCdEfGhIjKlMnOpQrStUvWx")
	want := "[打开交互页面](https://ask.example.com/r/req_jf/?k=TOK#sc.button=1&sc.style=primary&sc.icon=external-link)"
	if !strings.Contains(msg, want) {
		t.Fatalf("jsonforms interaction button should stay primary:\ngot:\n%s\nwant:\n%s", msg, want)
	}
}

func TestPageTemplateIncludesMarkdownAndThemeStyles(t *testing.T) {
	var buf bytes.Buffer
	if err := pageTpl.Execute(&buf, htmlData{
		Title:     "Test",
		Body:      "**hello**",
		Token:     "tok",
		JsonForms: false,
	}); err != nil {
		t.Fatalf("execute non-jsonforms template: %v", err)
	}
	nonJF := buf.String()
	for _, want := range []string{".markdown-body", ".md-table-wrap", "/static/markdown.bundle.js", "ask-theme-toggle", "renderBody()", "button.ask-theme-btn", "readpush-viewer-stage", "enhanceMarkdownTables"} {
		if !strings.Contains(nonJF, want) {
			t.Fatalf("non-jsonforms HTML missing %q", want)
		}
	}
	if strings.Contains(nonJF, "/static/jsonforms.bundle.js") {
		t.Fatal("non-jsonforms page should not load jsonforms.bundle.js")
	}

	buf.Reset()
	if err := pageTpl.Execute(&buf, htmlData{
		Title:     "JF",
		Body:      "desc",
		Token:     "tok",
		JsonForms: true,
	}); err != nil {
		t.Fatalf("execute jsonforms template: %v", err)
	}
	jf := buf.String()
	if !strings.Contains(jf, "/static/jsonforms.bundle.js") || strings.Contains(jf, "/static/markdown.bundle.js") {
		t.Fatal("jsonforms page should load jsonforms.bundle.js without duplicate markdown.bundle.js")
	}
}
