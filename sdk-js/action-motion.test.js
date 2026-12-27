import test from "node:test";
import assert from "node:assert/strict";

import {
  buildActionHref,
  buildActionMarkdown,
  appendActionMarkdown,
  normalizeActionIcon
} from "./action-motion.js";
import { preparePayload, decryptText } from "./e2ee.js";

test("normalizeActionIcon supports kebab-case and camelCase", () => {
  assert.equal(normalizeActionIcon("externalLink"), "external-link");
  assert.equal(normalizeActionIcon("message-circle"), "message-circle");
  assert.equal(normalizeActionIcon("phoneCall"), "phone-call");
  assert.equal(normalizeActionIcon("unknown-icon"), "");
});

test("buildActionMarkdown generates sccall with placeholders preserved", () => {
  const res = buildActionMarkdown({
    kind: "sccall",
    label: "签收 [订单]",
    host: "https://api.example.com/",
    path: "order/sign",
    query: {
      orderId: "123",
      uid: "{{{sc:user_id}}}",
      name: "{{{sc:user_name}}}"
    },
    style: "danger",
    icon: "check",
    title: "确认签收？"
  });
  assert.equal(res.ok, true);
  assert.match(res.markdown, /^\[签收 \(订单\)\]\(sccall:\/\/api\.example\.com\/order\/sign\?/);
  assert.ok(res.href.includes("uid={{{sc:user_id}}}"));
  assert.ok(res.href.includes("name={{{sc:user_name}}}"));
  assert.ok(res.href.includes("sc.button=1"));
  assert.ok(res.href.includes("sc.style=danger"));
  assert.ok(res.href.includes("sc.icon=check"));
  assert.ok(res.href.includes("sc.title="));
});

test("buildActionHref generates scopen with extras, fallback, market, flags", () => {
  const res = buildActionHref({
    kind: "scopen",
    label: "打开商城",
    package: "com.example.shop",
    extras: { orderId: "12345" },
    fallback: "https://shop.example.com/12345",
    market: "1",
    flags: ["new_task", "clear_top"],
    style: "default",
    icon: "externalLink",
    title: "打开商城"
  });
  assert.equal(res.ok, true);
  assert.ok(res.href.startsWith("scopen://com.example.shop?"));
  assert.ok(res.href.includes("orderId=12345"));
  assert.ok(res.href.includes("sc.icon=external-link"));
  assert.ok(res.href.includes("sc.flags=new_task%2Cclear_top"));
});

test("buildActionHref supports https hash mode preserving signed query and anchor", () => {
  const res = buildActionHref({
    kind: "https",
    label: "下载账单",
    url: "https://cos.example.com/a.pdf?sign=abc+1#sec-2",
    paramPlace: "hash",
    style: "default",
    icon: "download"
  });
  assert.equal(res.ok, true);
  assert.ok(res.href.startsWith("https://cos.example.com/a.pdf?sign=abc+1#sec-2&"));
  assert.ok(res.href.includes("sc.button=1"));
  assert.ok(res.href.includes("sc.icon=download"));
});

test("buildActionHref rejects private hosts, http, invalid package, sc.* params, long title", () => {
  const invalid = [
    { kind: "sccall", label: "A", host: "127.0.0.1" },
    { kind: "sccall", label: "A", host: "192.168.1.1" },
    { kind: "sccall", label: "A", host: "localhost" },
    { kind: "sccall", label: "A", host: "api.example.com", query: { "sc.button": "0" } },
    { kind: "sccall", label: "A", host: "api.example.com", title: "字".repeat(31) },
    { kind: "scopen", label: "A", package: "badpkg" },
    { kind: "https", label: "A", url: "http://example.com" },
    { kind: "https", label: "A", url: "https://10.0.0.2/a" }
  ];
  for (const spec of invalid) {
    const res = buildActionHref(spec);
    assert.equal(res.ok, false, `expected failure for ${JSON.stringify(spec)}`);
  }
});

test("appendActionMarkdown keeps each action button in its own paragraph", () => {
  const out = appendActionMarkdown(
    "正文内容",
    { kind: "https", label: "打开文档", url: "https://doc.max.ft07.com/guide/", paramPlace: "hash" },
    { kind: "sccall", label: "重启服务", host: "api.example.com", path: "/restart", style: "danger" }
  );
  assert.ok(out.includes("正文内容\n\n[打开文档]("));
  assert.ok(out.includes(")\n\n[重启服务]("));
});

test("e2ee preparePayload preserves MCD trailing ActionMotion attributes while encrypting label", () => {
  const { payload, key } = preparePayload(
    {
      title: "审批",
      body: "确认发布",
      mcd: ':::buttons\n- [批准发布](approve) style="primary" icon="check"\n:::'
    },
    "secret-pass"
  );
  const match = payload.mcd.match(/-\s*\[(enc:v1:[^\]]+)\]\(approve\)\s+style="primary"\s+icon="check"/);
  assert.ok(match, `unexpected encrypted mcd: ${payload.mcd}`);
  assert.equal(decryptText(match[1], key), "批准发布");
});
