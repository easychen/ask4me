package main

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	actionMotionMaxTitleRunes = 30
	actionMotionMaxQueryBytes = 2048
	actionMotionMaxParams     = 10
)

var (
	reActionPlaceholder = regexp.MustCompile(`\{\{\{sc:(?:user_name|user_id)\}\}\}`)
	reActionPackage     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)
	reActionIntentAct   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]*$`)
	reActionComponent   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]*(/[A-Za-z.][A-Za-z0-9_.$]*)?$`)
	reActionScheme      = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9+.-]*):\/\/`)
)

// ServerChan Max ActionMotion allowed Lucide icon names (normalized to kebab-case).
// Covers all 45 App whitelist icons (including the 11 Web+App intersection icons).
var actionIconWhitelist = map[string]struct{}{
	"zap":            {},
	"external-link":  {},
	"globe":          {},
	"bell":           {},
	"bell-ring":      {},
	"send":           {},
	"play":           {},
	"download":       {},
	"power":          {},
	"lock":           {},
	"unlock":         {},
	"shield-check":   {},
	"alert-triangle": {},
	"star":           {},
	"shopping-cart":  {},
	"credit-card":    {},
	"calendar":       {},
	"clock":          {},
	"mail":           {},
	"phone":          {},
	"phone-call":     {},
	"message-circle": {},
	"check":          {},
	"copy":           {},
	"gift":           {},
	"map-pin":        {},
	"puzzle":         {},
	"settings":       {},
	"share":          {},
	"ticket":         {},
	"key":            {},
	"qr-code":        {},
	"link":           {},
	"smartphone":     {},
	"home":           {},
	"camera":         {},
	"refresh-cw":     {},
	"rocket":         {},
	"wifi":           {},
	"lightbulb":      {},
	"thermometer":    {},
	"activity":       {},
	"terminal":       {},
	"code":           {},
	"file-text":      {},
}

var actionButtonStyles = map[string]struct{}{
	"primary": {},
	"default": {},
	"danger":  {},
}

var actionIntentFlags = map[string]struct{}{
	"new_task":   {},
	"clear_top":  {},
	"single_top": {},
	"clear_task": {},
	"no_history": {},
}

// actionMotionSpec describes a ServerChan Max ActionMotion button/link
// supporting sccall://, scopen://, and https:// (query or #fragment).
type actionMotionSpec struct {
	Kind       string            `json:"kind"`
	Label      string            `json:"label"`
	Button     *bool             `json:"button,omitempty"`
	Style      string            `json:"style,omitempty"`
	Icon       string            `json:"icon,omitempty"`
	Title      string            `json:"title,omitempty"`
	Confirm    bool              `json:"confirm,omitempty"`
	Host       string            `json:"host,omitempty"`
	Path       string            `json:"path,omitempty"`
	Query      map[string]string `json:"query,omitempty"`
	Package    string            `json:"package,omitempty"`
	Extras     map[string]string `json:"extras,omitempty"`
	Fallback   string            `json:"fallback,omitempty"`
	Market     string            `json:"market,omitempty"`
	Action     string            `json:"action,omitempty"`
	Component  string            `json:"component,omitempty"`
	Flags      []string          `json:"flags,omitempty"`
	URL        string            `json:"url,omitempty"`
	ParamPlace string            `json:"param_place,omitempty"`
}

func isServerChanMaxKey(sendkey string) bool {
	return strings.HasPrefix(strings.TrimSpace(sendkey), "scx-")
}

func normalizeActionStyle(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := actionButtonStyles[v]; ok {
		return v
	}
	return ""
}

// normalizeActionIcon converts camelCase / snake_case / kebab-case icon names
// to canonical kebab-case if present in the ServerChan Max whitelist.
func normalizeActionIcon(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if _, ok := actionIconWhitelist[low]; ok {
		return low
	}

	var b strings.Builder
	var prev rune
	for i, r := range s {
		switch {
		case r == '_' || r == '-' || unicode.IsSpace(r):
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
		case unicode.IsUpper(r):
			if i > 0 && prev != '-' && prev != '_' && !unicode.IsSpace(prev) && !unicode.IsUpper(prev) {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteRune(unicode.ToLower(r))
		}
		prev = r
	}
	candidate := strings.Trim(b.String(), "-")
	if _, ok := actionIconWhitelist[candidate]; ok {
		return candidate
	}
	return ""
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

func sanitizeActionButtonLabel(s string) string {
	v := strings.ReplaceAll(s, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	v = strings.ReplaceAll(v, "[", "(")
	v = strings.ReplaceAll(v, "]", ")")
	return strings.TrimSpace(v)
}

func bareActionHost(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.ToLower(h)
	h = strings.TrimSuffix(h, ".")
	return h
}

// isBlockedActionHost mirrors ServerChan Max's private/loopback/link-local guard.
func isBlockedActionHost(host string) bool {
	h := bareActionHost(host)
	if h == "" {
		return true
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			a, b := ip4[0], ip4[1]
			if a == 0 || a == 10 || a == 127 {
				return true
			}
			if a == 169 && b == 254 {
				return true
			}
			if a == 172 && b >= 16 && b <= 31 {
				return true
			}
			if a == 192 && b == 168 {
				return true
			}
			return false
		}
		// IPv6
		if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() {
			return true
		}
		if strings.HasPrefix(h, "fe80:") || strings.HasPrefix(h, "fc") || strings.HasPrefix(h, "fd") {
			return true
		}
		return false
	}
	if strings.Contains(h, ":") {
		if h == "::" || h == "::1" || strings.HasPrefix(h, "fe80:") || strings.HasPrefix(h, "fc") || strings.HasPrefix(h, "fd") {
			return true
		}
	}
	return false
}

func percentEncode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// encodeActionValue preserves {{{sc:user_name}}} and {{{sc:user_id}}} verbatim
// while percent-encoding all other characters.
func encodeActionValue(raw string) string {
	locs := reActionPlaceholder.FindAllStringIndex(raw, -1)
	if len(locs) == 0 {
		return percentEncode(raw)
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		b.WriteString(percentEncode(raw[last:loc[0]]))
		b.WriteString(raw[loc[0]:loc[1]])
		last = loc[1]
	}
	b.WriteString(percentEncode(raw[last:]))
	return b.String()
}

type actionPair struct {
	k string
	v string
}

func encodeActionPairs(pairs []actionPair, allowPlaceholders bool) string {
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		val := percentEncode(p.v)
		if allowPlaceholders {
			val = encodeActionValue(p.v)
		}
		parts = append(parts, percentEncode(p.k)+"="+val)
	}
	return strings.Join(parts, "&")
}

func validateActionParams(m map[string]string, label string) ([]actionPair, error) {
	if len(m) == 0 {
		return nil, nil
	}
	if len(m) > actionMotionMaxParams {
		return nil, fmt.Errorf("%s supports at most %d parameters", label, actionMotionMaxParams)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]actionPair, 0, len(keys))
	for _, rawKey := range keys {
		k := strings.TrimSpace(rawKey)
		if k == "" || strings.ContainsAny(k, " \t\r\n&#?") {
			return nil, fmt.Errorf("invalid %s parameter name %q", label, rawKey)
		}
		if strings.HasPrefix(strings.ToLower(k), "sc.") {
			return nil, fmt.Errorf("%s parameter %q must not start with sc.", label, k)
		}
		pairs = append(pairs, actionPair{k: k, v: m[rawKey]})
	}
	return pairs, nil
}

func normalizeActionHostInput(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	if h == "" {
		return "", errors.New("action_motion host is required")
	}
	if m := reActionScheme.FindStringSubmatch(h); m != nil {
		if !strings.EqualFold(m[1], "https") {
			return "", errors.New("action_motion sccall host only supports https")
		}
		h = strings.TrimSpace(h[len(m[0]):])
	}
	if h == "" {
		return "", errors.New("action_motion host is required")
	}
	if idx := strings.IndexByte(h, '/'); idx != -1 {
		if h[idx:] != "/" {
			return "", errors.New("action_motion host must not include path")
		}
		h = h[:idx]
	}
	if strings.ContainsAny(h, "?#@ \t\r\n") {
		return "", errors.New("action_motion host contains invalid characters")
	}
	u, err := url.Parse("https://" + h)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("invalid action_motion host")
	}
	if isBlockedActionHost(u.Hostname()) {
		return "", errors.New("action_motion host cannot point to private or local address")
	}
	return u.Host, nil
}

func checkActionHTTPSURL(raw, field string) (*url.URL, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil, fmt.Errorf("action_motion %s is required", field)
	}
	if strings.ContainsAny(v, " \t\r\n") {
		return nil, fmt.Errorf("action_motion %s must not contain whitespace", field)
	}
	u, err := url.Parse(v)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("action_motion %s must be a valid https URL", field)
	}
	if isBlockedActionHost(u.Hostname()) {
		return nil, fmt.Errorf("action_motion %s cannot point to private or local address", field)
	}
	return u, nil
}

func buildActionMotionHref(spec actionMotionSpec) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if kind == "sccallback" {
		kind = "sccall"
	}
	if kind != "sccall" && kind != "scopen" && kind != "https" {
		return "", fmt.Errorf("unsupported action_motion kind %q (expected sccall, scopen, or https)", spec.Kind)
	}

	label := sanitizeActionButtonLabel(spec.Label)
	if label == "" {
		return "", errors.New("action_motion label is required")
	}

	asButton := true
	if spec.Button != nil {
		asButton = *spec.Button
	}

	style := ""
	if strings.TrimSpace(spec.Style) != "" {
		style = normalizeActionStyle(spec.Style)
		if style == "" {
			return "", fmt.Errorf("unsupported action_motion style %q (expected primary, default, or danger)", spec.Style)
		}
	} else if asButton {
		style = "primary"
	}

	icon := normalizeActionIcon(spec.Icon)

	title := strings.TrimSpace(spec.Title)
	if kind != "https" && len([]rune(title)) > actionMotionMaxTitleRunes {
		return "", fmt.Errorf("action_motion title must be at most %d characters", actionMotionMaxTitleRunes)
	}

	var scPairs []actionPair
	if asButton {
		scPairs = append(scPairs, actionPair{k: "sc.button", v: "1"})
		if style != "" {
			scPairs = append(scPairs, actionPair{k: "sc.style", v: style})
		}
		if icon != "" {
			scPairs = append(scPairs, actionPair{k: "sc.icon", v: icon})
		}
	}

	switch kind {
	case "https":
		if _, err := checkActionHTTPSURL(spec.URL, "url"); err != nil {
			return "", err
		}
		rawURL := strings.TrimSpace(spec.URL)
		if len(scPairs) == 0 {
			return rawURL, nil
		}
		scQS := encodeActionPairs(scPairs, false)
		place := strings.ToLower(strings.TrimSpace(spec.ParamPlace))
		if place == "" {
			place = "query"
		}
		if place != "query" && place != "hash" {
			return "", fmt.Errorf("unsupported action_motion param_place %q (expected query or hash)", spec.ParamPlace)
		}

		baseWithoutHash := rawURL
		rawHash := ""
		if idx := strings.IndexByte(rawURL, '#'); idx != -1 {
			baseWithoutHash = rawURL[:idx]
			rawHash = rawURL[idx+1:]
		}
		if place == "hash" {
			nextHash := scQS
			if rawHash != "" {
				nextHash = rawHash + "&" + scQS
			}
			return baseWithoutHash + "#" + nextHash, nil
		}

		basePath := baseWithoutHash
		rawQuery := ""
		if idx := strings.IndexByte(baseWithoutHash, '?'); idx != -1 {
			basePath = baseWithoutHash[:idx]
			rawQuery = baseWithoutHash[idx+1:]
		}
		nextQuery := scQS
		if rawQuery != "" {
			nextQuery = rawQuery + "&" + scQS
		}
		if len(nextQuery) > actionMotionMaxQueryBytes {
			return "", errors.New("action_motion query exceeds 2048 bytes")
		}
		out := basePath + "?" + nextQuery
		if rawHash != "" {
			out += "#" + rawHash
		}
		return out, nil

	case "sccall":
		host, err := normalizeActionHostInput(spec.Host)
		if err != nil {
			return "", err
		}
		p := strings.TrimSpace(spec.Path)
		if strings.ContainsAny(p, " \t\r\n?#") {
			return "", errors.New("action_motion path must not contain whitespace, ? or #")
		}
		if p != "" && !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		userPairs, err := validateActionParams(spec.Query, "query")
		if err != nil {
			return "", err
		}
		allPairs := append(userPairs, scPairs...)
		if title != "" {
			allPairs = append(allPairs, actionPair{k: "sc.title", v: title})
		}
		if spec.Confirm {
			allPairs = append(allPairs, actionPair{k: "sc.confirm", v: "1"})
		}
		qs := encodeActionPairs(allPairs, true)
		if len(qs) > actionMotionMaxQueryBytes {
			return "", errors.New("action_motion query exceeds 2048 bytes")
		}
		if qs == "" {
			return "sccall://" + host + p, nil
		}
		return "sccall://" + host + p + "?" + qs, nil

	case "scopen":
		pkg := strings.TrimSuffix(strings.TrimSpace(spec.Package), "/")
		if pkg == "" || len(pkg) > 255 || !reActionPackage.MatchString(pkg) {
			return "", errors.New("invalid action_motion scopen package name")
		}
		userPairs, err := validateActionParams(spec.Extras, "extras")
		if err != nil {
			return "", err
		}
		tail := make([]actionPair, 0, 6)
		if fb := strings.TrimSpace(spec.Fallback); fb != "" {
			if _, err := checkActionHTTPSURL(fb, "fallback"); err != nil {
				return "", err
			}
			tail = append(tail, actionPair{k: "sc.fallback", v: fb})
		}
		if mk := strings.TrimSpace(spec.Market); mk != "" {
			if mk != "0" && mk != "1" {
				mu, err := url.Parse(mk)
				if err != nil || (!strings.EqualFold(mu.Scheme, "market") && !strings.EqualFold(mu.Scheme, "https")) {
					return "", errors.New("invalid action_motion market URL")
				}
				if strings.EqualFold(mu.Scheme, "https") {
					if _, err := checkActionHTTPSURL(mk, "market"); err != nil {
						return "", err
					}
				}
			}
			tail = append(tail, actionPair{k: "sc.market", v: mk})
		}
		if act := strings.TrimSpace(spec.Action); act != "" {
			if !reActionIntentAct.MatchString(act) {
				return "", errors.New("invalid action_motion sc.action")
			}
			tail = append(tail, actionPair{k: "sc.action", v: act})
		}
		if comp := strings.TrimSpace(spec.Component); comp != "" {
			if !reActionComponent.MatchString(comp) {
				return "", errors.New("invalid action_motion sc.component")
			}
			tail = append(tail, actionPair{k: "sc.component", v: comp})
		}
		if len(spec.Flags) > 0 {
			cleanFlags := make([]string, 0, len(spec.Flags))
			for _, f := range spec.Flags {
				fv := strings.TrimSpace(f)
				if fv == "" {
					continue
				}
				if _, ok := actionIntentFlags[fv]; !ok {
					return "", fmt.Errorf("unsupported action_motion flag %q", fv)
				}
				cleanFlags = append(cleanFlags, fv)
			}
			if len(cleanFlags) > 0 {
				tail = append(tail, actionPair{k: "sc.flags", v: strings.Join(cleanFlags, ",")})
			}
		}
		if title != "" {
			tail = append(tail, actionPair{k: "sc.title", v: title})
		}
		if spec.Confirm {
			tail = append(tail, actionPair{k: "sc.confirm", v: "1"})
		}
		allPairs := append(userPairs, scPairs...)
		allPairs = append(allPairs, tail...)
		qs := encodeActionPairs(allPairs, false)
		if len(qs) > actionMotionMaxQueryBytes {
			return "", errors.New("action_motion query exceeds 2048 bytes")
		}
		if qs == "" {
			return "scopen://" + pkg, nil
		}
		return "scopen://" + pkg + "?" + qs, nil
	}

	return "", errors.New("unsupported action_motion kind")
}

func buildActionMotionMarkdown(spec actionMotionSpec) (string, error) {
	href, err := buildActionMotionHref(spec)
	if err != nil {
		return "", err
	}
	label := sanitizeActionButtonLabel(spec.Label)
	return fmt.Sprintf("[%s](%s)", label, href), nil
}

// makeServerChanActionMotionLink builds a ServerChan Max ActionMotion sccall:// button link
// targeting Ask4Me's /r/<id>/submit?k=...&action=...&callback=1 endpoint.
func makeServerChanActionMotionLink(interactionURL, actionValue, style, icon, confirmTitle string) (string, bool) {
	u, err := url.Parse(interactionURL)
	if err != nil || u.Host == "" {
		return "", false
	}
	if !strings.EqualFold(strings.TrimSpace(u.Scheme), "https") {
		return "", false
	}
	if isBlockedActionHost(u.Hostname()) {
		return "", false
	}
	tokenPlain := strings.TrimSpace(u.Query().Get("k"))
	if tokenPlain == "" {
		return "", false
	}

	st := normalizeActionStyle(style)
	if st == "" {
		st = "default"
	}
	ic := normalizeActionIcon(icon)
	ct := truncateRunes(strings.TrimSpace(confirmTitle), actionMotionMaxTitleRunes)

	build := func(includeTitle bool) string {
		pairs := []actionPair{
			{k: "action", v: actionValue},
			{k: "callback", v: "1"},
			{k: "k", v: tokenPlain},
			{k: "sc.button", v: "1"},
			{k: "sc.style", v: st},
		}
		if ic != "" {
			pairs = append(pairs, actionPair{k: "sc.icon", v: ic})
		}
		if includeTitle && ct != "" {
			pairs = append(pairs, actionPair{k: "sc.title", v: ct})
		}
		qs := encodeActionPairs(pairs, false)
		if len(qs) > actionMotionMaxQueryBytes {
			return ""
		}
		p := strings.TrimSuffix(u.Path, "/") + "/submit"
		return "sccall://" + u.Host + p + "?" + qs
	}

	if href := build(true); href != "" {
		return href, true
	}
	if href := build(false); href != "" {
		return href, true
	}
	return "", false
}

// makeInteractionButtonMarkdown builds a solo-paragraph https:// ActionMotion button
// using #fragment parameters so the original ?k=<token> query stays untouched.
func makeInteractionButtonMarkdown(interactionURL, label, style string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(interactionURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return "", false
	}
	if isBlockedActionHost(u.Hostname()) {
		return "", false
	}
	st := normalizeActionStyle(style)
	if st == "" {
		st = "primary"
	}
	lbl := sanitizeActionButtonLabel(label)
	if lbl == "" {
		lbl = "打开交互页面"
	}
	raw := strings.TrimSpace(interactionURL)
	scFrag := fmt.Sprintf("sc.button=1&sc.style=%s&sc.icon=external-link", st)
	if idx := strings.IndexByte(raw, '#'); idx != -1 {
		base := raw[:idx]
		frag := raw[idx+1:]
		if frag != "" {
			return fmt.Sprintf("[%s](%s#%s&%s)", lbl, base, frag, scFrag), true
		}
		return fmt.Sprintf("[%s](%s#%s)", lbl, base, scFrag), true
	}
	return fmt.Sprintf("[%s](%s#%s)", lbl, raw, scFrag), true
}

func (s *server) buildServerChanMessage(ar askRequest, interactionURL, sendkey string) string {
	msg := s.notificationBody(ar)
	encrypted := s.e2eeActive(ar)
	useActionMotion := isServerChanMaxKey(sendkey) || ar.ServerChanActionMotion
	wantActionLinks := ar.ServerChanActionLinks || ar.ServerChanActionMotion

	hasActionButtons := false

	if wantActionLinks && !encrypted {
		spec := parseMCD(ar.MCD)
		if len(spec.Buttons) > 0 && (ar.JsonForms == nil || len(bytes.TrimSpace(ar.JsonForms.Schema)) == 0) {
			if useActionMotion {
				actionBlocks := make([]string, 0, len(spec.Buttons))
				for i, b := range spec.Buttons {
					style := b.Style
					if style == "" {
						if i == 0 {
							style = "primary"
						} else {
							style = "default"
						}
					}
					confirmTitle := b.Title
					if confirmTitle == "" {
						confirmTitle = b.Label
					}
					link, ok := makeServerChanActionMotionLink(interactionURL, b.Value, style, b.Icon, confirmTitle)
					if !ok {
						actionBlocks = nil
						break
					}
					label := sanitizeActionButtonLabel(b.Label)
					if label == "" {
						label = b.Value
					}
					actionBlocks = append(actionBlocks, fmt.Sprintf("[%s](%s)", label, link))
				}
				if len(actionBlocks) > 0 {
					msg = msg + "\n\n" + strings.Join(actionBlocks, "\n\n")
					hasActionButtons = true
				}
			} else {
				actionLinks := make([]string, 0, len(spec.Buttons))
				for _, b := range spec.Buttons {
					link, ok := makeServerChanActionLink(interactionURL, b.Value)
					if !ok {
						actionLinks = nil
						break
					}
					label := escapeMarkdownLinkText(b.Label)
					title := sanitizeMarkdownLinkTitle(b.Label)
					actionLinks = append(actionLinks, fmt.Sprintf("- [%s](%s \"%s\")", label, link, title))
				}
				if len(actionLinks) > 0 {
					msg = msg + "\n\n" + "### Actions" + "\n\n" + strings.Join(actionLinks, "\n") + "\n---\n"
					hasActionButtons = true
				}
			}
		}
	}

	if !encrypted && len(ar.ActionMotion) > 0 {
		extraBlocks := make([]string, 0, len(ar.ActionMotion))
		for _, spec := range ar.ActionMotion {
			if md, err := buildActionMotionMarkdown(spec); err == nil && md != "" {
				extraBlocks = append(extraBlocks, md)
			}
		}
		if len(extraBlocks) > 0 {
			msg = msg + "\n\n" + strings.Join(extraBlocks, "\n\n")
			hasActionButtons = true
		}
	}

	if interactionURL != "" {
		if useActionMotion {
			btnLabel := "打开交互页面"
			if encrypted {
				btnLabel = "打开加密页面"
			}
			hasJsonForms := ar.JsonForms != nil && len(bytes.TrimSpace(ar.JsonForms.Schema)) > 0
			btnStyle := "primary"
			if hasActionButtons && !hasJsonForms {
				btnStyle = "default"
			}
			if btnMD, ok := makeInteractionButtonMarkdown(interactionURL, btnLabel, btnStyle); ok {
				msg = msg + "\n\n" + btnMD
				return msg
			}
		}
		msg = msg + "\n\n" + fmt.Sprintf("[%s](<%s>)", interactionURL, interactionURL)
	}

	return msg
}
