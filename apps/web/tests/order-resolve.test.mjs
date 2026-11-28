import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

// Static UI with intercepted synthetic API responses only; no gateway, no
// real refund and no real payment is involved.
const base = "http://127.0.0.1:19879";

test(
  "admin payment review: filters, two-phase refund, seat override and payment conflicts",
  { timeout: 45000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {Orders} from './business';
          createRoot(document.getElementById('fixture')).render(
            React.createElement(React.Fragment, null,
              React.createElement('section', {className: 'admin-fixture'}, React.createElement(Orders, {admin: true})),
              React.createElement('section', {className: 'member-fixture'}, React.createElement(Orders, {})),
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
    const writes = [],
      errors = [];
    page.on("pageerror", (e) => errors.push(e.message));
    const now = Date.now();
    const adminOrders = [
      {
        id: "review-order",
        userEmail: "12345678@qq.com",
        plan: { id: "seat-plan", name: "限席权益" },
        amountCents: 1000,
        state: "paid_review",
        tradeNo: "TRADE-REVIEW-1",
        reviewReason: "兑换通知超过兑换记录有效期",
        paidAt: now - 60000,
        createdAt: now - 120000,
        resolveCheck: {
          fulfillable: true,
          seatShortage: true,
          activeHolders: 1,
          reservedSeats: 0,
          maxActiveHolders: 1,
          currentPlanName: "旧权益",
        },
      },
      {
        id: "locked-order",
        userEmail: "87654321@qq.com",
        plan: { name: "限席权益" },
        amountCents: 1000,
        state: "refund_pending",
        tradeNo: "TRADE-LOCKED-1",
        refundLockedBy: "admin-one",
        refundLockedAt: now - 30000,
        createdAt: now - 200000,
      },
      {
        id: "paid-order",
        userEmail: "11112222@qq.com",
        plan: { name: "开放权益" },
        amountCents: 1000,
        state: "paid",
        tradeNo: "TRADE-PAID-1",
        createdAt: now - 300000,
      },
    ];
    const memberOrders = [
      { id: "member-locked", plan: { name: "限席权益" }, amountCents: 1000, state: "refund_pending", createdAt: now },
      { id: "member-wallet", plan: { name: "限席权益" }, amountCents: 1000, state: "refunded", resolution: "credited_wallet", createdAt: now - 1 },
      { id: "member-offline", plan: { name: "限席权益" }, amountCents: 1000, state: "refunded", resolution: "refunded_offline", createdAt: now - 2 },
    ];
    const conflictID = "a".repeat(64);
    await page.route("**/*", async (route) => {
      const request = route.request(),
        url = new URL(request.url());
      if (url.origin !== base) return route.abort();
      if (url.pathname === "/")
        return route.fulfill({ contentType: "text/html", body: '<div id="fixture"></div>' });
      if (url.pathname === "/api/admin/orders")
        return route.fulfill({ json: { orders: adminOrders } });
      if (url.pathname === "/api/orders")
        return route.fulfill({ json: { orders: memberOrders } });
      if (url.pathname === "/api/admin/payment-conflicts" && request.method() === "GET")
        return route.fulfill({
          json: {
            conflicts: [
              {
                id: conflictID,
                channelId: "alipay",
                tradeNo: "LONG-TRADE",
                outTradeNo: "missing-order",
                truncated: true,
                amountCents: 1234,
                currency: "CNY",
                reason: "amount_mismatch",
                state: "open",
                firstSeenAt: now,
                lastSeenAt: now,
                count: 2,
              },
            ],
          },
        });
      if (request.method() !== "GET") {
        writes.push({ path: url.pathname, body: request.postDataJSON() });
        return route.fulfill({ json: { ok: true } });
      }
      return route.fulfill({ status: 404, json: { error: "unexpected" } });
    });
    try {
      await page.goto(base);
      await page.addStyleTag({ content: style });
      await page.addScriptTag({ content: script });
      const admin = page.locator(".admin-fixture");
      await expect(admin.getByRole("row").filter({ hasText: "paid-order" })).toHaveCount(1);
      await admin.getByRole("combobox", { name: "兑换状态" }).selectOption("paid_review");
      await expect(admin.getByRole("row").filter({ hasText: "paid-order" })).toHaveCount(0);
      await expect(admin.getByRole("row").filter({ hasText: "review-order" })).toHaveCount(1);
      await admin.getByRole("combobox", { name: "兑换状态" }).selectOption("all");
      await admin.getByRole("textbox", { name: "兑换编号 / 邮箱 / 交易号" }).fill("trade-locked");
      await expect(admin.getByRole("row").filter({ hasText: "locked-order" })).toHaveCount(1);
      await expect(admin.getByRole("row").filter({ hasText: "review-order" })).toHaveCount(0);
      await expect(admin.locator("table").first()).toContainText("线下退款处理中");
      await admin.getByRole("textbox", { name: "兑换编号 / 邮箱 / 交易号" }).fill("");
      await expect(admin.getByRole("link", { name: "继续兑换" })).toHaveCount(0);

      // paid_review: seat judgement, override gate and the refund lock.
      await admin.getByRole("row").filter({ hasText: "review-order" }).getByRole("button", { name: "处置" }).click();
      let dialog = page.getByRole("dialog");
      await expect(dialog).toContainText("原权益限席权益");
      await expect(dialog).toContainText("当前权益旧权益");
      await expect(dialog).toContainText("兑换通知超过兑换记录有效期");
      await expect(dialog).toContainText("在持 1 / 预占 0 / 上限 1；名额不足");
      await expect(dialog).toContainText("必须先“锁定并开始线下退款”");
      const fulfill = dialog.getByRole("button", { name: "补发权益" });
      await expect(fulfill).toBeDisabled();
      await dialog.getByRole("textbox", { name: "处置备注（2–200 字）" }).fill("补偿用户");
      await dialog.getByRole("checkbox", { name: /超额补发/ }).check();
      await expect(fulfill).toBeEnabled();
      let prompt = "";
      page.once("dialog", (d) => {
        prompt = d.message();
        d.accept();
      });
      await fulfill.click();
      await expect.poll(() => writes.length).toBe(1);
      assert.match(prompt, /超额补发/);
      assert.equal(writes[0].path, "/api/admin/orders/review-order/resolve");
      assert.deepEqual(writes[0].body, { action: "fulfill", note: "补偿用户", forceExceedSeats: true });

      await admin.getByRole("row").filter({ hasText: "review-order" }).getByRole("button", { name: "处置" }).click();
      dialog = page.getByRole("dialog");
      await dialog.getByRole("textbox", { name: "处置备注（2–200 字）" }).fill("准备线下退款");
      page.once("dialog", (d) => d.accept());
      await dialog.getByRole("button", { name: "锁定并开始线下退款" }).click();
      await expect.poll(() => writes.length).toBe(2);
      assert.deepEqual(writes[1].body, { action: "start_offline_refund", note: "准备线下退款" });

      // refund_pending: only complete or reopen, with the lock warning.
      await admin.getByRole("row").filter({ hasText: "locked-order" }).getByRole("button", { name: "登记退款 / 退回" }).click();
      dialog = page.getByRole("dialog");
      await expect(dialog).toContainText("锁定人 admin-one");
      await expect(dialog).toContainText("退款结果不明时请保持锁定");
      await expect(dialog.getByRole("button", { name: "补发权益" })).toHaveCount(0);
      await expect(dialog.getByRole("button", { name: "转入枫叶" })).toHaveCount(0);
      await dialog.getByRole("textbox", { name: "处置备注（2–200 字）" }).fill("网关已退款");
      await dialog.getByRole("textbox", { name: /退款凭证/ }).fill("RF-0001");
      await dialog.getByRole("button", { name: "登记退款凭证并结案" }).click();
      await expect.poll(() => writes.length).toBe(3);
      assert.deepEqual(writes[2].body, { action: "complete_offline_refund", note: "网关已退款", refundReference: "RF-0001" });

      // Payment conflicts list and resolution.
      const conflicts = page.getByLabel("付款冲突记录");
      await expect(conflicts).toContainText("12.34 元");
      await expect(conflicts).toContainText("已截断");
      await expect(conflicts).toContainText("金额不符");
      await conflicts.getByRole("button", { name: "登记退款并结案" }).click();
      dialog = page.getByRole("dialog");
      await dialog.getByRole("textbox", { name: "处置备注（2–200 字）" }).fill("已原路退回");
      await dialog.getByRole("textbox", { name: /退款凭证/ }).fill("RF-CONFLICT-1");
      await dialog.getByRole("button", { name: "确认结案" }).click();
      await expect.poll(() => writes.length).toBe(4);
      assert.equal(writes[3].path, `/api/admin/payment-conflicts/${conflictID}/resolve`);
      assert.deepEqual(writes[3].body, { note: "已原路退回", refundReference: "RF-CONFLICT-1" });

      // Members see the refund outcome but nothing about who handled it.
      const member = page.locator(".member-fixture");
      await expect(member.getByRole("row").filter({ hasText: "member-locked" })).toContainText("退款处理中");
      await expect(member.getByRole("row").filter({ hasText: "member-wallet" })).toContainText("已转入枫叶");
      await expect(member.getByRole("row").filter({ hasText: "member-offline" })).toContainText("已线下退款");
      await expect(member.getByLabel("付款冲突记录")).toHaveCount(0);
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);
