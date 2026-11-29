import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

// Synthetic intercepted responses only; nothing reaches a mirror or executor.
const base = "http://127.0.0.1:19880";

test(
  "executor relay options, GOST download statistics, mirror probe and mirror settings",
  { timeout: 45000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {ResourcePage} from './admin';
          import {GostMirrorSettings} from './gost-mirrors';
          createRoot(document.getElementById('fixture')).render(
            React.createElement(React.Fragment, null,
              React.createElement('section', {className: 'executors-fixture'}, React.createElement(ResourcePage, {kind: 'executors'})),
              React.createElement('section', {className: 'settings-fixture'}, React.createElement(GostMirrorSettings, {})),
            ),
          );
        `,
        resolveDir: fileURLToPath(new URL("../src/", import.meta.url)),
        loader: "jsx",
      },
      bundle: true,
      write: false,
      outdir: "in-memory",
      format: "iife",
      platform: "browser",
    });
    const script = compiled.outputFiles.find((f) => f.path.endsWith(".js")).text;
    const style = compiled.outputFiles.find((f) => f.path.endsWith(".css")).text;
    const browser = await chromium.launch({
      headless: true,
      ...(process.platform === "win32" ? { channel: "chrome" } : {}),
    });
    const page = await browser.newPage({ viewport: { width: 1440, height: 2200 } });
    const writes = [],
      errors = [];
    page.on("pageerror", (e) => errors.push(e.message));
    const executors = [
      { id: "cn-exec", name: "国内执行机", status: "active", online: true, slots: 2, activeTasks: 1, relayPushEnabled: true, relayPriority: "preferred", capabilities: ["gost_accelerate_v1"], lastSeenAt: Date.now() },
      { id: "old-exec", name: "旧执行机", status: "active", online: true, slots: 1, activeTasks: 0, relayPushEnabled: false, capabilities: [], lastSeenAt: Date.now() },
    ];
    await page.route("**/*", async (route) => {
      const request = route.request(),
        url = new URL(request.url());
      if (url.origin !== base) return route.abort();
      if (url.pathname === "/")
        return route.fulfill({ contentType: "text/html", body: '<div id="fixture"></div>' });
      if (url.pathname === "/api/admin/executors" && request.method() === "GET")
        return route.fulfill({ json: { executors } });
      if (url.pathname === "/api/admin/gost-download-stats")
        return route.fulfill({
          json: {
            last24h: [
              { source: "cache", hits: 7, attempts: 7, successes: 7, successRate: 1, avgDurationMs: 300, failures: {} },
              { source: "mirror:ghfast.top", hits: 0, attempts: 5, successes: 0, successRate: 0, avgDurationMs: 0, failures: { http: 3, sha: 2 }, alert: true },
            ],
            last20: [{ source: "direct", hits: 2, attempts: 4, successes: 2, successRate: 0.5, avgDurationMs: 4200, failures: { slow: 2 } }],
            alerts: ["mirror:ghfast.top"],
          },
        });
      if (url.pathname === "/api/admin/executors/cn-exec/probe-gost-mirrors")
        return route.fulfill({
          json: {
            results: [
              { mirror: "https://cdn.gh-proxy.org/", ok: true, status: 206, ms: 180 },
              { mirror: "https://ghfast.top/", ok: false, status: 200, ms: 90, reason: "html" },
            ],
          },
        });
      if (url.pathname === "/api/admin/settings" && request.method() === "GET")
        return route.fulfill({ json: { gostMirrors: ["https://ghfast.top/"], gostMirrorDefaults: ["https://cdn.gh-proxy.org/"] } });
      if (request.method() !== "GET") {
        const body = request.postDataJSON();
        writes.push({ path: url.pathname, method: request.method(), body });
        if (url.pathname === "/api/admin/settings")
          return route.fulfill({ json: { gostMirrors: body.gostMirrors } });
        if (request.method() === "POST" && url.pathname === "/api/admin/executors")
          return route.fulfill({ json: { executor: { id: "new" }, token: "fixture-token" } });
        return route.fulfill({ json: { ok: true } });
      }
      return route.fulfill({ status: 404, json: { error: "unexpected" } });
    });
    try {
      await page.goto(base);
      await page.addStyleTag({ content: style });
      await page.addScriptTag({ content: script });
      const list = page.locator(".executors-fixture");
      const cn = list.getByRole("row").filter({ hasText: "国内执行机" });
      await expect(cn).toContainText("1 / 2");
      await expect(cn).toContainText("优先");
      await expect(list.getByRole("row").filter({ hasText: "旧执行机" })).toContainText("普通");

      await cn.getByRole("button", { name: "编辑" }).click();
      let dialog = page.getByRole("dialog");
      await expect(dialog.getByRole("checkbox", { name: /SSH 推送 GOST/ })).toBeChecked();
      await expect(dialog.getByRole("combobox", { name: "自备中转任务优先级" })).toHaveValue("preferred");
      await dialog.getByRole("combobox", { name: "自备中转任务优先级" }).selectOption("normal");
      await dialog.getByRole("button", { name: "保存" }).click();
      await expect.poll(() => writes.length).toBe(1);
      assert.equal(writes[0].method, "PATCH");
      assert.deepEqual(writes[0].body, { name: "国内执行机", status: "active", relayPushEnabled: true, relayPriority: "normal" });

      await list.getByRole("button", { name: "新增" }).click();
      dialog = page.getByRole("dialog");
      await expect(dialog.getByRole("checkbox", { name: /SSH 推送 GOST/ })).toHaveCount(0);
      await dialog.getByRole("textbox", { name: "执行机名称" }).fill("新执行机");
      await dialog.getByRole("button", { name: "保存" }).click();
      await expect.poll(() => writes.length).toBe(2);
      assert.deepEqual(writes[1].body, { name: "新执行机" });
      // Creating shows the one-time enrollment token once the response is
      // handled (the write above is recorded before that); wait for it, close it.
      const tokenDialog = page.getByRole("dialog").filter({ hasText: "fixture-token" });
      await expect(tokenDialog).toBeVisible();
      await tokenDialog.getByRole("button", { name: /关闭/ }).first().click();
      await expect(page.getByRole("dialog")).toHaveCount(0);

      const stats = page.getByLabel("GOST 下载统计");
      await expect(stats).toContainText("远端缓存复用");
      await expect(stats).toContainText("加速站 ghfast.top");
      await expect(stats).toContainText("建议替换");
      await expect(stats).toContainText("HTTP 错误 3，校验不符 2");
      await expect(stats).toContainText("低速熔断 2");
      await expect(stats.getByRole("alert")).toContainText("最近 5 次真实回退连续失败");
      await expect(stats.getByRole("button", { name: "用「旧执行机」点测" })).toHaveCount(0);
      await stats.getByRole("button", { name: "用「国内执行机」点测" }).click();
      await expect(stats).toContainText("206");
      await expect(stats).toContainText("返回网页");
      await expect(stats).toContainText("此检测仅代表所选执行机视角存活");

      const settings = page.locator(".settings-fixture");
      const box = settings.getByRole("textbox", { name: "加速前缀（每行一个）" });
      await expect(box).toHaveValue("https://ghfast.top/");
      await box.fill("https://cdn.gh-proxy.org/\n\n  https://ghfast.top/  \n");
      await settings.getByRole("button", { name: "保存加速站" }).click();
      await expect.poll(() => writes.length).toBe(3);
      const saved = writes.find((w) => w.path === "/api/admin/settings");
      assert.deepEqual(saved.body, { gostMirrors: ["https://cdn.gh-proxy.org/", "https://ghfast.top/"] });
      await expect(settings).toContainText("加速站列表已保存");
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);
