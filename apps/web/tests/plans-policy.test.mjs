import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

const base = "http://127.0.0.1:19878";

test(
  "entitlement policy controls and member eligibility explanations stay explicit",
  { timeout: 30000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {ResourcePage} from './admin';
          import {Plans, Wallet} from './business';
          createRoot(document.getElementById('fixture')).render(
            React.createElement(React.Fragment, null,
              React.createElement('section', {className: 'admin-fixture'}, React.createElement(ResourcePage, {kind: 'plans'})),
              React.createElement('section', {className: 'member-fixture'}, React.createElement(Plans, {
                user: {balanceCents: 0, emailVerifiedAt: 1},
                onRefresh: () => {},
              })),
              React.createElement('section', {className: 'wallet-fixture'}, React.createElement(Wallet, {
                onRefresh: () => {},
              })),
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
    const script = compiled.outputFiles.find((file) =>
      file.path.endsWith(".js"),
    ).text;
    const style = compiled.outputFiles.find((file) =>
      file.path.endsWith(".css"),
    ).text;
    const browser = await chromium.launch({
      headless: true,
      ...(process.platform === "win32" ? { channel: "chrome" } : {}),
    });
    const page = await browser.newPage({
      viewport: { width: 1440, height: 1200 },
    });
    const writes = [],
      errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const basePlan = {
      id: "holders-plan",
      name: "老用户权益",
      level: 2,
      priceCents: 1000,
      days: 30,
      trafficBytes: 100000000000,
      rateMbps: 20,
      enabled: true,
      maxPurchasesPerUser: 0,
      currentHoldersOnly: true,
      trial: false,
    };
    const memberPlans = [
      {
        ...basePlan,
        eligible: false,
        reason: "此权益仅允许当前有效持有者续兑",
      },
      {
        ...basePlan,
        id: "trial-plan",
        name: "体验权益",
        currentHoldersOnly: false,
        trial: true,
        maxPurchasesPerUser: 1,
        eligible: true,
        reason: "",
      },
      {
        ...basePlan,
        id: "open-plan",
        name: "开放权益",
        currentHoldersOnly: false,
        eligible: true,
        reason: "",
      },
      {
        ...basePlan,
        id: "unlisted-plan",
        name: "已下架权益",
        enabled: false,
        currentHoldersOnly: false,
        eligible: true,
        reason: "",
      },
    ];
    await page.route("**/*", async (requestRoute) => {
      const request = requestRoute.request(),
        url = new URL(request.url());
      if (url.origin !== base) return requestRoute.abort();
      if (url.pathname === "/")
        return requestRoute.fulfill({
          contentType: "text/html",
          body: '<div id="fixture"></div>',
        });
      if (url.pathname === "/api/admin/plans" && request.method() === "GET")
        return requestRoute.fulfill({ json: { plans: [basePlan] } });
      if (url.pathname === "/api/wallet" && request.method() === "GET")
        return requestRoute.fulfill({ json: { balanceCents: 0, ledger: [] } });
      if (url.pathname === "/api/plans" && request.method() === "GET")
        return requestRoute.fulfill({
          json: {
            plans: memberPlans,
            purchasedCounts: { "trial-plan": 1 },
            purchaseRequireVerifiedEmail: false,
          },
        });
      if (
        url.pathname === "/api/payment-channels" &&
        request.method() === "GET"
      )
        return requestRoute.fulfill({ json: { channels: [] } });
      if (request.method() !== "GET") {
        writes.push({
          path: url.pathname,
          method: request.method(),
          body: request.postDataJSON(),
        });
        return requestRoute.fulfill({ json: { ok: true } });
      }
      return requestRoute.fulfill({
        status: 404,
        json: { error: "unexpected" },
      });
    });
    try {
      await page.goto(base);
      await page.addStyleTag({ content: style });
      await page.addScriptTag({ content: script });

      const member = page.locator(".member-fixture");
      await expect(member.locator(".summary")).toContainText("可用枫叶：0 个");
      await expect(page.locator(".wallet-fixture .stat-value")).toHaveText(
        "0 个",
      );
      const holderCard = member
        .locator(".card")
        .filter({ hasText: "老用户权益" });
      await expect(holderCard).toContainText("仅限当前持有人续兑");
      await expect(holderCard).toContainText("此权益仅允许当前有效持有者续兑");
      await expect(
        holderCard.getByRole("button", { name: "暂不可兑换" }),
      ).toBeDisabled();
      const trialCard = member.locator(".card").filter({ hasText: "体验权益" });
      await expect(trialCard).toContainText("每位用户限兑1次，已兑换1次");
      await expect(trialCard).toContainText("已达到此权益的兑换次数上限");
      await expect(trialCard).not.toContainText("终身");
      await expect(
        trialCard.getByRole("button", { name: "暂不可兑换" }),
      ).toBeDisabled();
      await expect(
        member
          .locator(".card")
          .filter({ hasText: "开放权益" })
          .getByRole("button", { name: "选择权益" }),
      ).toBeEnabled();
      const unlistedCard = member
        .locator(".card")
        .filter({ hasText: "已下架权益" });
      await expect(unlistedCard).toContainText("已下架 · 仅限当前持有人续兑");
      await expect(unlistedCard).toContainText(
        "仅当前仍有效且持有此权益的用户可续兑",
      );
      await expect(
        unlistedCard.getByRole("button", { name: "选择权益" }),
      ).toBeEnabled();

      const admin = page.locator(".admin-fixture");
      await admin
        .getByRole("row")
        .filter({ hasText: "老用户权益" })
        .getByRole("button", { name: "编辑" })
        .click();
      const dialog = page.getByRole("dialog");
      const holders = dialog.getByRole("checkbox", {
        name: "仅允许当前该权益有效用户兑换",
      });
      await expect(holders).toBeChecked();
      await expect(
        dialog.getByRole("checkbox", { name: /体验权益/ }),
      ).toHaveCount(0);
      await dialog
        .getByRole("spinbutton", { name: "每人限兑次数（0不限兑）" })
        .fill("2");
      await dialog.getByRole("button", { name: "保存" }).click();
      await expect.poll(() => writes.length).toBe(1);
      assert.equal(writes[0].path, "/api/admin/plans/holders-plan");
      assert.equal(writes[0].method, "PUT");
      assert.equal(writes[0].body.currentHoldersOnly, true);
      assert.equal(writes[0].body.maxPurchasesPerUser, 2);
      assert.equal("trial" in writes[0].body, false);
      page.once("dialog", (confirmation) => confirmation.accept());
      await admin
        .getByRole("row")
        .filter({ hasText: "老用户权益" })
        .getByRole("button", { name: "重置限兑计数" })
        .click();
      await expect.poll(() => writes.length).toBe(2);
      assert.equal(
        writes[1].path,
        "/api/admin/plans/holders-plan/reset-redemption-count",
      );
      assert.equal(writes[1].method, "POST");
      assert.deepEqual(writes[1].body, {});
      await expect(admin).toContainText("已重置“老用户权益”所有用户的限兑计数");
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);

test(
  "seat limits: admin usage column, lowering confirmation, sold-out cards and waitlisted orders",
  { timeout: 30000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {ResourcePage} from './admin';
          import {Plans, Orders} from './business';
          createRoot(document.getElementById('fixture')).render(
            React.createElement(React.Fragment, null,
              React.createElement('section', {className: 'admin-fixture'}, React.createElement(ResourcePage, {kind: 'plans'})),
              React.createElement('section', {className: 'member-fixture'}, React.createElement(Plans, {
                user: {balanceCents: 0, emailVerifiedAt: 1},
                onRefresh: () => {},
              })),
              React.createElement('section', {className: 'orders-fixture'}, React.createElement(Orders, {})),
              React.createElement('section', {className: 'admin-orders-fixture'}, React.createElement(Orders, {admin: true})),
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
    const script = compiled.outputFiles.find((file) =>
      file.path.endsWith(".js"),
    ).text;
    const style = compiled.outputFiles.find((file) =>
      file.path.endsWith(".css"),
    ).text;
    const browser = await chromium.launch({
      headless: true,
      ...(process.platform === "win32" ? { channel: "chrome" } : {}),
    });
    const page = await browser.newPage({
      viewport: { width: 1440, height: 1600 },
    });
    const writes = [],
      errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const plan = {
      id: "seat-plan",
      name: "限席权益",
      level: 1,
      priceCents: 1000,
      days: 30,
      trafficBytes: 100000000000,
      rateMbps: 20,
      enabled: true,
      maxPurchasesPerUser: 0,
      currentHoldersOnly: false,
      trial: false,
      maxActiveHolders: 5,
    };
    const adminPlans = [
      { ...plan, activeHolders: 3, reservedSeats: 2, remainingSeats: 0 },
      {
        ...plan,
        id: "open-plan",
        name: "不限权益",
        maxActiveHolders: 0,
        activeHolders: 1,
        reservedSeats: 0,
      },
    ];
    const memberPlans = [
      {
        ...plan,
        remainingSeats: 0,
        soldOut: true,
        eligible: false,
        reason: "该权益当前名额已满",
      },
      {
        ...plan,
        id: "holder-plan",
        name: "持有人权益",
        remainingSeats: 0,
        soldOut: false,
        eligible: true,
      },
      {
        ...plan,
        id: "spare-plan",
        name: "余量权益",
        remainingSeats: 3,
        eligible: true,
      },
    ];
    const now = Date.now();
    const orders = [
      {
        id: "waiting-order",
        plan: { name: "限席权益" },
        amountCents: 1000,
        state: "pending",
        seatWaitlisted: true,
        createdAt: now,
        expiresAt: now + 600000,
      },
      {
        id: "cancelled-order",
        plan: { name: "限席权益" },
        amountCents: 1000,
        state: "cancelled",
        createdAt: now - 1000,
        expiresAt: now + 600000,
      },
      {
        id: "payable-order",
        plan: { name: "余量权益" },
        amountCents: 1000,
        state: "pending",
        paymentUrl: "https://gateway.invalid/pay",
        createdAt: now - 2000,
        expiresAt: now + 600000,
      },
    ];
    await page.route("**/*", async (requestRoute) => {
      const request = requestRoute.request(),
        url = new URL(request.url());
      if (url.origin !== base) return requestRoute.abort();
      if (url.pathname === "/")
        return requestRoute.fulfill({
          contentType: "text/html",
          body: '<div id="fixture"></div>',
        });
      if (url.pathname === "/api/admin/plans" && request.method() === "GET")
        return requestRoute.fulfill({ json: { plans: adminPlans } });
      if (url.pathname === "/api/plans" && request.method() === "GET")
        return requestRoute.fulfill({
          json: { plans: memberPlans, purchasedCounts: {} },
        });
      if (url.pathname === "/api/orders" && request.method() === "GET")
        return requestRoute.fulfill({ json: { orders } });
      if (url.pathname === "/api/admin/orders" && request.method() === "GET")
        return requestRoute.fulfill({
          json: {
            orders: orders.map(({ paymentUrl, ...row }) => ({
              ...row,
              userEmail: "12345678@qq.com",
            })),
          },
        });
      if (url.pathname === "/api/payment-channels")
        return requestRoute.fulfill({ json: { channels: [] } });
      if (url.pathname === "/api/admin/payment-conflicts")
        return requestRoute.fulfill({ json: { conflicts: [] } });
      if (request.method() !== "GET") {
        writes.push({
          path: url.pathname,
          method: request.method(),
          body: request.postDataJSON(),
        });
        return requestRoute.fulfill({ json: { ok: true } });
      }
      return requestRoute.fulfill({
        status: 404,
        json: { error: "unexpected" },
      });
    });
    try {
      await page.goto(base);
      await page.addStyleTag({ content: style });
      await page.addScriptTag({ content: script });

      const admin = page.locator(".admin-fixture");
      await expect(
        admin.getByRole("row").filter({ hasText: "限席权益" }),
      ).toContainText("3 / 5（预占 2）");
      await expect(
        admin.getByRole("row").filter({ hasText: "不限权益" }),
      ).toContainText("1 / 不限");
      await expect(admin).toContainText("明确填写 0 才解除上限");

      await admin
        .getByRole("row")
        .filter({ hasText: "限席权益" })
        .getByRole("button", { name: "编辑" })
        .click();
      const dialog = page.getByRole("dialog");
      const limit = dialog.getByRole("spinbutton", {
        name: "在持席位上限（0不限）",
      });
      await expect(limit).toHaveValue("5");
      await limit.fill("2");
      let prompt = "";
      page.once("dialog", (confirmation) => {
        prompt = confirmation.message();
        confirmation.dismiss();
      });
      await dialog.getByRole("button", { name: "保存" }).click();
      await expect
        .poll(() => prompt)
        .toContain("将有 2 张已获配的待付单转为等待空位");
      assert.match(prompt, /现有持有人继续持有，新客暂停兑换/);
      await expect(dialog).toContainText("已取消保存");
      assert.equal(writes.length, 0);
      await limit.fill("4");
      page.once("dialog", (confirmation) => {
        prompt = confirmation.message();
        confirmation.accept();
      });
      await dialog.getByRole("button", { name: "保存" }).click();
      await expect.poll(() => writes.length).toBe(1);
      assert.match(prompt, /将有 1 张已获配的待付单转为等待空位/);
      assert.doesNotMatch(prompt, /新客暂停兑换/);
      assert.equal(writes[0].method, "PUT");
      assert.equal(writes[0].body.maxActiveHolders, 4);
      for (const key of [
        "activeHolders",
        "reservedSeats",
        "remainingSeats",
        "seatUsage",
        "soldOut",
      ])
        assert.equal(key in writes[0].body, false, key + " was submitted");

      const member = page.locator(".member-fixture");
      const soldOut = member.locator(".card").filter({ hasText: "限席权益" });
      await expect(soldOut).toContainText("名额已满");
      await expect(soldOut).toContainText("该权益当前名额已满");
      await expect(soldOut).not.toContainText("当前持有人可续兑");
      await expect(
        soldOut.getByRole("button", { name: "暂不可兑换" }),
      ).toBeDisabled();
      const holder = member.locator(".card").filter({ hasText: "持有人权益" });
      await expect(holder).toContainText("名额已满 · 当前持有人可续兑");
      await expect(
        holder.getByRole("button", { name: "选择权益" }),
      ).toBeEnabled();
      const spare = member.locator(".card").filter({ hasText: "余量权益" });
      await expect(spare).toContainText("剩余名额 3 / 上限 5");
      await expect(spare).not.toContainText("名额已满");

      const memberOrders = page.locator(".orders-fixture");
      const waiting = memberOrders
        .getByRole("row")
        .filter({ hasText: "waiting-order" });
      await expect(waiting).toContainText("名额调整，正在等待空位");
      await expect(waiting).toContainText("等待空位");
      await expect(
        waiting.getByRole("link", { name: "继续兑换" }),
      ).toHaveCount(0);
      await expect(
        memberOrders.getByRole("row").filter({ hasText: "cancelled-order" }),
      ).toContainText("已取消");
      await expect(
        memberOrders
          .getByRole("row")
          .filter({ hasText: "payable-order" })
          .getByRole("link", { name: "继续兑换" }),
      ).toHaveCount(1);
      page.once("dialog", (confirmation) => confirmation.accept());
      await waiting.getByRole("button", { name: "取消兑换" }).click();
      await expect.poll(() => writes.length).toBe(2);
      assert.equal(writes[1].path, "/api/orders/waiting-order/cancel");
      assert.equal(writes[1].method, "POST");

      const adminOrders = page.locator(".admin-orders-fixture");
      await expect(
        adminOrders.getByRole("row").filter({ hasText: "waiting-order" }),
      ).toContainText("等待空位");
      await expect(
        adminOrders.getByRole("link", { name: "继续兑换" }),
      ).toHaveCount(0);
      await expect(
        adminOrders.getByRole("button", { name: "取消兑换" }),
      ).toHaveCount(0);
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);
