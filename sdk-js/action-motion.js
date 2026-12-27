const MAX_TITLE_RUNES = 30;
const MAX_QUERY_BYTES = 2048;
const MAX_PARAMS = 10;

const PLACEHOLDER_RE = /\{\{\{sc:(?:user_name|user_id)\}\}\}/g;
const SCHEME_RE = /^([a-z][a-z0-9+.-]*):\/\//i;
const PACKAGE_RE = /^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$/;
const ACTION_RE = /^[A-Za-z][A-Za-z0-9_.]*$/;
const COMPONENT_RE = /^[A-Za-z][A-Za-z0-9_.]*(\/[A-Za-z.][A-Za-z0-9_.$]*)?$/;

export const ACTION_STYLES = new Set(["primary", "default", "danger"]);
export const ACTION_FLAGS = new Set([
  "new_task",
  "clear_top",
  "single_top",
  "clear_task",
  "no_history"
]);

export const ACTION_ICON_WHITELIST = new Set([
  "zap",
  "external-link",
  "globe",
  "bell",
  "bell-ring",
  "send",
  "play",
  "download",
  "power",
  "lock",
  "unlock",
  "shield-check",
  "alert-triangle",
  "star",
  "shopping-cart",
  "credit-card",
  "calendar",
  "clock",
  "mail",
  "phone",
  "phone-call",
  "message-circle",
  "check",
  "copy",
  "gift",
  "map-pin",
  "puzzle",
  "settings",
  "share",
  "ticket",
  "key",
  "qr-code",
  "link",
  "smartphone",
  "home",
  "camera",
  "refresh-cw",
  "rocket",
  "wifi",
  "lightbulb",
  "thermometer",
  "activity",
  "terminal",
  "code",
  "file-text"
]);

function utf8Bytes(str) {
  return Buffer.byteLength(String(str ?? ""), "utf8");
}

function runeLength(str) {
  return Array.from(String(str ?? "")).length;
}

export function normalizeActionIcon(raw) {
  const s = String(raw ?? "").trim();
  if (!s) return "";
  const low = s.toLowerCase();
  if (ACTION_ICON_WHITELIST.has(low)) return low;
  const kebab = s
    .replace(/([a-z0-9])([A-Z])/g, "$1-$2")
    .replace(/[_\s]+/g, "-")
    .replace(/-+/g, "-")
    .replace(/^-|-$/g, "")
    .toLowerCase();
  return ACTION_ICON_WHITELIST.has(kebab) ? kebab : "";
}

function sanitizeLabel(label) {
  return String(label ?? "")
    .replace(/[\r\n]+/g, " ")
    .replace(/\[/g, "(")
    .replace(/\]/g, ")")
    .trim();
}

function bareHost(host) {
  return String(host ?? "")
    .trim()
    .replace(/^\[|\]$/g, "")
    .toLowerCase()
    .replace(/\.$/, "");
}

export function isBlockedActionHost(host) {
  const h = bareHost(host);
  if (!h) return true;
  if (h === "localhost" || h.endsWith(".localhost") || h.endsWith(".local")) return true;
  if (!h.includes(":")) {
    const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(h);
    if (!m) return false;
    const [a, b, c, d] = [Number(m[1]), Number(m[2]), Number(m[3]), Number(m[4])];
    if (a > 255 || b > 255 || c > 255 || d > 255) return true;
    if (a === 0 || a === 10 || a === 127) return true;
    if (a === 169 && b === 254) return true;
    if (a === 172 && b >= 16 && b <= 31) return true;
    if (a === 192 && b === 168) return true;
    return false;
  }
  if (h === "::" || h === "::1") return true;
  if (h.startsWith("fe80:") || h.startsWith("fc") || h.startsWith("fd")) return true;
  return false;
}

function encodeActionValue(raw, allowPlaceholders = false) {
  const str = String(raw ?? "");
  if (!allowPlaceholders) return encodeURIComponent(str);
  const out = [];
  let last = 0;
  for (const m of str.matchAll(PLACEHOLDER_RE)) {
    const at = m.index ?? 0;
    out.push(encodeURIComponent(str.slice(last, at)), m[0]);
    last = at + m[0].length;
  }
  out.push(encodeURIComponent(str.slice(last)));
  return out.join("");
}

function encodePairs(pairs, allowPlaceholders = false) {
  return pairs
    .map(([k, v]) => `${encodeURIComponent(k)}=${encodeActionValue(v, allowPlaceholders)}`)
    .join("&");
}

function parseParamsObject(obj, label) {
  if (!obj || typeof obj !== "object") return { ok: true, pairs: [] };
  const entries = Object.entries(obj).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  if (entries.length > MAX_PARAMS) {
    return { ok: false, error: `${label} supports at most ${MAX_PARAMS} parameters`, pairs: [] };
  }
  const pairs = [];
  for (const [rawKey, rawVal] of entries) {
    const key = String(rawKey).trim();
    if (!key || /[\s&#?]/.test(key)) {
      return { ok: false, error: `invalid ${label} parameter name "${rawKey}"`, pairs: [] };
    }
    if (key.toLowerCase().startsWith("sc.")) {
      return { ok: false, error: `${label} parameter "${key}" must not start with sc.`, pairs: [] };
    }
    pairs.push([key, String(rawVal ?? "")]);
  }
  return { ok: true, pairs };
}

function normalizeHostInput(raw) {
  let h = String(raw ?? "").trim();
  if (!h) return { ok: false, error: "host is required", host: "" };
  const m = SCHEME_RE.exec(h);
  if (m) {
    if (m[1].toLowerCase() !== "https") {
      return { ok: false, error: "sccall host only supports https", host: "" };
    }
    h = h.slice(m[0].length).trim();
  }
  if (!h) return { ok: false, error: "host is required", host: "" };
  const slash = h.indexOf("/");
  if (slash !== -1) {
    if (h.slice(slash) !== "/") {
      return { ok: false, error: "host must not include path", host: "" };
    }
    h = h.slice(0, slash);
  }
  if (/[?#@\s]/.test(h)) return { ok: false, error: "host contains invalid characters", host: "" };
  let u;
  try {
    u = new URL(`https://${h}`);
  } catch {
    return { ok: false, error: "invalid host", host: "" };
  }
  if (!u.hostname || isBlockedActionHost(u.hostname)) {
    return { ok: false, error: "host cannot point to private or local address", host: "" };
  }
  return { ok: true, host: u.host };
}

function checkHttpsUrl(raw, field) {
  const v = String(raw ?? "").trim();
  if (!v) return { ok: false, error: `${field} is required` };
  if (/\s/.test(v)) return { ok: false, error: `${field} must not contain whitespace` };
  let u;
  try {
    u = new URL(v);
  } catch {
    return { ok: false, error: `${field} must be a valid https URL` };
  }
  if (u.protocol !== "https:") return { ok: false, error: `${field} must be a valid https URL` };
  if (!u.hostname || isBlockedActionHost(u.hostname)) {
    return { ok: false, error: `${field} cannot point to private or local address` };
  }
  return { ok: true, url: v };
}

export function buildActionHref(spec = {}) {
  let kind = String(spec.kind ?? "").trim().toLowerCase();
  if (kind === "sccallback") kind = "sccall";
  if (kind !== "sccall" && kind !== "scopen" && kind !== "https") {
    return { ok: false, error: `unsupported kind "${spec.kind}"`, href: "" };
  }

  const label = sanitizeLabel(spec.label);
  if (!label) return { ok: false, error: "label is required", href: "" };

  const asButton = spec.button !== false;
  let style = "";
  if (spec.style !== undefined && String(spec.style).trim() !== "") {
    const st = String(spec.style).trim().toLowerCase();
    if (!ACTION_STYLES.has(st)) {
      return { ok: false, error: `unsupported style "${spec.style}"`, href: "" };
    }
    style = st;
  } else if (asButton) {
    style = "primary";
  }

  const icon = normalizeActionIcon(spec.icon);
  const title = String(spec.title ?? "").trim();
  if (kind !== "https" && runeLength(title) > MAX_TITLE_RUNES) {
    return { ok: false, error: `title must be at most ${MAX_TITLE_RUNES} characters`, href: "" };
  }

  const scPairs = [];
  if (asButton) {
    scPairs.push(["sc.button", "1"]);
    if (style) scPairs.push(["sc.style", style]);
    if (icon) scPairs.push(["sc.icon", icon]);
  }

  if (kind === "https") {
    const checked = checkHttpsUrl(spec.url, "url");
    if (!checked.ok) return { ok: false, error: checked.error, href: "" };
    const rawUrl = checked.url;
    if (scPairs.length === 0) return { ok: true, href: rawUrl };

    const scQs = encodePairs(scPairs, false);
    const place = String(spec.paramPlace ?? spec.param_place ?? "query").trim().toLowerCase();
    if (place !== "query" && place !== "hash") {
      return { ok: false, error: `unsupported paramPlace "${place}"`, href: "" };
    }

    const hashIdx = rawUrl.indexOf("#");
    const baseWithoutHash = hashIdx === -1 ? rawUrl : rawUrl.slice(0, hashIdx);
    const rawHash = hashIdx === -1 ? "" : rawUrl.slice(hashIdx + 1);

    if (place === "hash") {
      const nextHash = rawHash ? `${rawHash}&${scQs}` : scQs;
      return { ok: true, href: `${baseWithoutHash}#${nextHash}` };
    }

    const qIdx = baseWithoutHash.indexOf("?");
    const basePath = qIdx === -1 ? baseWithoutHash : baseWithoutHash.slice(0, qIdx);
    const rawQuery = qIdx === -1 ? "" : baseWithoutHash.slice(qIdx + 1);
    const nextQuery = rawQuery ? `${rawQuery}&${scQs}` : scQs;
    if (utf8Bytes(nextQuery) > MAX_QUERY_BYTES) {
      return { ok: false, error: "query exceeds 2048 bytes", href: "" };
    }
    return { ok: true, href: `${basePath}?${nextQuery}${rawHash ? `#${rawHash}` : ""}` };
  }

  if (kind === "sccall") {
    const hostRes = normalizeHostInput(spec.host);
    if (!hostRes.ok) return { ok: false, error: hostRes.error, href: "" };
    let p = String(spec.path ?? "").trim();
    if (/[\s?#]/.test(p)) return { ok: false, error: "path must not contain whitespace, ? or #", href: "" };
    if (p && !p.startsWith("/")) p = `/${p}`;

    const parsed = parseParamsObject(spec.query, "query");
    if (!parsed.ok) return { ok: false, error: parsed.error, href: "" };

    const allPairs = [...parsed.pairs, ...scPairs];
    if (title) allPairs.push(["sc.title", title]);
    if (spec.confirm) allPairs.push(["sc.confirm", "1"]);

    const qs = encodePairs(allPairs, true);
    if (utf8Bytes(qs) > MAX_QUERY_BYTES) {
      return { ok: false, error: "query exceeds 2048 bytes", href: "" };
    }
    return { ok: true, href: `sccall://${hostRes.host}${p}${qs ? `?${qs}` : ""}` };
  }

  // scopen
  const pkg = String(spec.package ?? spec.pkg ?? "").trim().replace(/\/$/, "");
  if (!pkg || pkg.length > 255 || !PACKAGE_RE.test(pkg)) {
    return { ok: false, error: "invalid scopen package name", href: "" };
  }
  const parsed = parseParamsObject(spec.extras, "extras");
  if (!parsed.ok) return { ok: false, error: parsed.error, href: "" };

  const tail = [];
  if (spec.fallback && String(spec.fallback).trim()) {
    const fb = checkHttpsUrl(spec.fallback, "fallback");
    if (!fb.ok) return { ok: false, error: fb.error, href: "" };
    tail.push(["sc.fallback", fb.url]);
  }
  if (spec.market !== undefined && String(spec.market).trim() !== "") {
    const mk = String(spec.market).trim();
    if (mk !== "0" && mk !== "1") {
      let mu;
      try {
        mu = new URL(mk);
      } catch {
        return { ok: false, error: "invalid market URL", href: "" };
      }
      if (mu.protocol !== "market:" && mu.protocol !== "https:") {
        return { ok: false, error: "invalid market URL", href: "" };
      }
      if (mu.protocol === "https:") {
        const checked = checkHttpsUrl(mk, "market");
        if (!checked.ok) return { ok: false, error: checked.error, href: "" };
      }
    }
    tail.push(["sc.market", mk]);
  }
  if (spec.action && String(spec.action).trim()) {
    const act = String(spec.action).trim();
    if (!ACTION_RE.test(act)) return { ok: false, error: "invalid sc.action", href: "" };
    tail.push(["sc.action", act]);
  }
  if (spec.component && String(spec.component).trim()) {
    const comp = String(spec.component).trim();
    if (!COMPONENT_RE.test(comp)) return { ok: false, error: "invalid sc.component", href: "" };
    tail.push(["sc.component", comp]);
  }
  if (Array.isArray(spec.flags) && spec.flags.length > 0) {
    const clean = [];
    for (const f of spec.flags) {
      const fv = String(f ?? "").trim();
      if (!fv) continue;
      if (!ACTION_FLAGS.has(fv)) return { ok: false, error: `unsupported flag "${fv}"`, href: "" };
      clean.push(fv);
    }
    if (clean.length > 0) tail.push(["sc.flags", clean.join(",")]);
  }
  if (title) tail.push(["sc.title", title]);
  if (spec.confirm) tail.push(["sc.confirm", "1"]);

  const allPairs = [...parsed.pairs, ...scPairs, ...tail];
  const qs = encodePairs(allPairs, false);
  if (utf8Bytes(qs) > MAX_QUERY_BYTES) {
    return { ok: false, error: "query exceeds 2048 bytes", href: "" };
  }
  return { ok: true, href: `scopen://${pkg}${qs ? `?${qs}` : ""}` };
}

export function buildActionMarkdown(spec = {}) {
  const res = buildActionHref(spec);
  if (!res.ok) return { ...res, markdown: "" };
  const label = sanitizeLabel(spec.label);
  return { ...res, markdown: `[${label}](${res.href})` };
}

export function appendActionMarkdown(body, ...specs) {
  const blocks = [];
  const trimmed = String(body ?? "").replace(/\s+$/u, "");
  if (trimmed) blocks.push(trimmed);
  for (const spec of specs) {
    const res = buildActionMarkdown(spec);
    if (!res.ok) {
      throw new Error(`Invalid ActionMotion spec: ${res.error}`);
    }
    blocks.push(res.markdown);
  }
  return blocks.join("\n\n");
}
