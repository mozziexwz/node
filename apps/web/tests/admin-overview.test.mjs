import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

const base = "http://127.0.0.1:19882";

test(
  "admin overview flags money waiting for review and the audit page filters by source and text",
  { timeout: 40000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {Overview} from './console';
          import {AuditLog} from './audit-log';
          window.navigated = [];
          createRoot(document.getElementById('fixture')).render(
            React.createElement(React.Fragment, null,
              React.createElement('section', {className: 'overview-fixture'}, React.createElement(Overview, {navigate: (v) => window.navigated.push(v)})),
              React.createElement('section', {className: 'audit-fixture'}, React.createElement(AuditLog)),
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
    const page = await browser.newPage({ viewport: { width: 1440, height: 1800 } });
    const errors = [],
      auditQueries = [];
    page.on("pageerror", (e) => errors.push(e.message));
    const now = Date.now();
    await page.route("**/*", async (route) => {
      const url = new URL(route.request().url());
      if (url.origin !== base) return route.abort();
      if (url.pathname === "/")
        return route.fulfill({ contentType: "text/html", body: '<div id="fixture"></div>' });
      if (url.pathname === "/api/admin/overview")
        return route.fulfill({
          json: {
            users: 12, tasks: 30, routes: 3, orders: 40, tickets: 5,
            activeMembers: 7, paidReviewOrders: 2, refundPendingOrders: 1, openPaymentConflicts: 1,
            openTickets: 3, unreadTickets: 2, onlineAgents: 2, totalAgents: 3, onlineExecutors: 1, totalExecutors: 1,
            monthPaidOrders: 9, monthPaidCents: 123400,
            backupUsedPercent: 91, backupStatus: "warning", backupEstimatedAt: now, backupEstimatedBytes: 76 << 20,
          },
        });
      if (url.pathname === "/api/admin/audit") {
        auditQueries.push({ source: url.searchParams.get("source"), q: url.searchParams.get("q") || "" });
        const source = url.searchParams.get("source");
        const events = [
          { source: "identity", action: "user.save.force_exceed_seats", actor: "admin-1", actorEmail: "88888888@qq.com", target: "member-1", reason: "补偿用户", createdAt: now },
          { source: "commerce", action: "order.resolve.credit_wallet", userId: "admin-1", actorEmail: "88888888@qq.com", objectId: "order-9", note: "转入", createdAt: now - 1000 },
        ].filter((e) => source === "all" || e.source === source);
        return route.fulfill({ json: { events, total: events.length } });
      }
      return route.fulfill({ json: {} });
    });
    try {
      await page.goto(base);
      await page.addStyleTag({ content: style });
      await page.addScriptTag({ content: script });
      const overview = page.locator(".overview-fixture");
      const banner = overview.getByRole("alert");
      await expect(banner).toContainText("2 笔待人工核对，1 笔线下退款处理中，1 条付款冲突待处理");
      await banner.getByRole("link", { name: "前往兑换记录管理" }).click();
      assert.deepEqual(await page.evaluate(() => window.navigated), ["orders"]);
      await expect(overview).toContainText("有效会员");
      await expect(overview).toContainText("2 个有未读回复");
      await expect(overview).toContainText("1234");
      await expect(overview).toContainText("2 / 3");
      await expect(overview.getByLabel("备份容量")).toContainText("91%");
      await expect(overview.getByLabel("备份容量")).toContainText("统计于");
      await expect(overview).toContainText("100 MiB 硬上限");

      const audit = page.locator(".audit-fixture");
      await expect(audit.getByRole("row").filter({ hasText: "user.save.force_exceed_seats" })).toContainText("88888888@qq.com");
      await expect(audit.getByRole("row").filter({ hasText: "order.resolve.credit_wallet" })).toContainText("order-9");
      await audit.getByRole("combobox", { name: "按来源筛选" }).selectOption("commerce");
      await expect(audit.getByRole("row").filter({ hasText: "user.save" })).toHaveCount(0);
      await audit.getByRole("searchbox", { name: "搜索动作、操作者或对象" }).fill("order-9");
      await expect.poll(() => auditQueries.at(-1)).toEqual({ source: "commerce", q: "order-9" });
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);
