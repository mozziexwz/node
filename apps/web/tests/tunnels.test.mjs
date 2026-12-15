import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

const base = "http://127.0.0.1:19877";

test(
  "route management exposes entitlement level and explicit customer-rule purge",
  { timeout: 30000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {RouteBuilder} from './tunnels';
          import {memberFrontAction} from './rule-change';
          window.memberFrontAction = memberFrontAction;
          createRoot(document.getElementById('fixture')).render(React.createElement(RouteBuilder));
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
      viewport: { width: 1440, height: 1000 },
    });
    const writes = [],
      errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const routeRecord = {
      id: "route-jp",
      name: "日本线路",
      order: 1,
      level: 2,
      type: "port_forward",
      trafficMode: "both",
      trafficMultiplierPermille: 1000,
      entryAgentId: "agent-entry",
      entryAddresses: [],
      addressPreference: "auto",
      hops: [],
      exit: { agentIds: [] },
      requireFront: false,
      allowAnyFrontSource: true,
      enabled: true,
      online: true,
      rateMbps: 10,
      lineInfo: {
        mode: "same",
        lines: { telecom: "CN2 GIA", unicom: "9929" },
      },
    };
    const secondRoute = {
      ...routeRecord,
      id: "route-us",
      name: "美国线路",
      order: 2,
      level: 3,
      type: "tunnel",
      exit: { agentIds: ["agent-exit"], protocol: "tcp", strategy: "round" },
      allowAnyFrontSource: false,
      allowAnyHopSource: true,
      lineInfo: undefined,
    };
    await page.route("**/*", async (requestRoute) => {
      const request = requestRoute.request(),
        url = new URL(request.url());
      if (url.origin !== base) return requestRoute.abort();
      if (url.pathname === "/")
        return requestRoute.fulfill({
          contentType: "text/html",
          body: '<div id="fixture"></div>',
        });
      if (url.pathname === "/api/admin/user-rules")
        return requestRoute.fulfill({json:{rules:[
          {id:"udp-active",routeId:"route-jp",udp:"on",state:"active"},
          {id:"udp-paused",routeId:"route-jp",udp:"on",state:"paused"},
        ]}});
      if (url.pathname === "/api/admin/routes" && request.method() === "GET")
        return requestRoute.fulfill({
          json: { routes: [routeRecord, secondRoute] },
        });
      if (
        url.pathname === "/api/admin/relay-agents" &&
        request.method() === "GET"
      )
        return requestRoute.fulfill({
          json: {
            agents: [
              {
                id: "agent-entry",
                name: "入口节点",
                address: "198.51.100.10",
                online: true,
              },
              {
                id: "agent-exit",
                name: "出口节点",
                address: "198.51.100.20",
                online: true,
              },
            ],
          },
        });
      if (request.method() !== "GET") {
        writes.push({
          path: url.pathname,
          method: request.method(),
          body: request.postDataJSON(),
        });
        if (url.pathname.endsWith("/migrate-rules"))
          return requestRoute.fulfill({
            json: {
              migrationId: request.postDataJSON().migrationId,
              accepted: [{ruleId: "test-pair"}],
              ready: [],
              completed: [],
              skipped: [],
              failed: [],
            },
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
      const actions = await page.evaluate(() => {
        const cut = { migrating: true, migrationStage: "tightening_acl" };
        return [
          window.memberFrontAction(cut),
          window.memberFrontAction({ ...cut, hasFront: true }),
          window.memberFrontAction({ ...cut, migrationBlocksFront: true }),
          window.memberFrontAction({ ...cut, reconcileState: "recovery_required" }),
          window.memberFrontAction({ ...cut, migrationStage: "preparing_downstream" }),
        ];
      });
      assert.deepEqual(actions, ["attach", "reprovision", "", "", ""]);
      const row = page.getByRole("row").filter({ hasText: "日本线路" });
      await expect(row).toContainText("L2");
      // The line description sits under the name; a carrier left blank is not shown.
      await expect(row.locator(".line-summary .badge")).toHaveText("双程");
      await expect(row.locator(".line-summary .item")).toHaveText([
        "电信 CN2 GIA",
        "联通 9929",
      ]);
      const secondRow = page.getByRole("row").filter({ hasText: "美国线路" });
      await expect(secondRow.locator(".line-summary")).toHaveCount(0);
      await expect(
        row.getByRole("button", { name: "上移 日本线路" }),
      ).toBeDisabled();
      await expect(
        row.getByRole("button", { name: "下移 日本线路" }),
      ).toBeEnabled();
      await expect(
        secondRow.getByRole("button", { name: "上移 美国线路" }),
      ).toBeEnabled();
      await expect(
        secondRow.getByRole("button", { name: "下移 美国线路" }),
      ).toBeDisabled();
      page.once("dialog", (dialog) => {
        assert.match(dialog.message(), /先停止接纳新配置/);
        assert.match(dialog.message(), /撤销全部客户中转/);
        assert.match(dialog.message(), /影响现有连接/);
        void dialog.accept();
      });
      await row
        .getByRole("button", { name: "下线并撤销全部配置", exact: true })
        .click();
      await expect
        .poll(
          () =>
            writes.filter((item) => item.path.endsWith("purge-rules")).length,
        )
        .toBe(1);
      assert.deepEqual(writes.slice(0, 1), [
        {
          path: "/api/admin/routes/route-jp/purge-rules",
          method: "POST",
          body: { confirm: true, closeAdmissions: true },
        },
      ]);
      await row.getByRole("button", { name: "下移 日本线路" }).click();
      await expect
        .poll(() => writes.filter((item) => item.path.endsWith("/move")).length)
        .toBe(1);
      assert.deepEqual(
        writes.find((item) => item.path.endsWith("/move")),
        {
          path: "/api/admin/routes/route-jp/move",
          method: "POST",
          body: { direction: "down" },
        },
      );
      await row.getByRole("button", { name: "编辑", exact: true }).click();
      const dialog = page.getByRole("dialog");
      await expect(dialog.getByLabel("权益等级")).toHaveValue("2");
      // The saved description opens in its mode; switching keeps only the new mode's lines.
      await expect(dialog.getByRole("radio", { name: "① 双程线路" })).toBeChecked();
      await expect(dialog.getByLabel("电信线路")).toHaveValue("CN2 GIA");
      await expect(dialog.getByLabel("移动线路")).toHaveValue("");
      await dialog.getByText("② 去程 / 回程线路").click();
      await expect(dialog.getByLabel("电信线路")).toHaveCount(0);
      await dialog.getByLabel("电信去程线路").fill(" 163 ");
      await dialog.getByLabel("移动回程线路").fill("CMIN2");
      // The rate and access settings are open from the start, nothing to expand.
      await expect(
        dialog.getByRole("heading", { name: "速率与访问设置", exact: true }),
      ).toBeVisible();
      await expect(dialog.getByLabel("每端口速率上限（Mbps）")).toBeVisible();
      const anySource = dialog.getByLabel(/前置模式不限制入口源 IP/);
      await expect(anySource).toBeVisible();
      await expect(anySource).toBeChecked();
      await anySource.uncheck();
      // A port forward has no hop after its entry, so no hop switch, and a
      // value ticked while the editor showed a tunnel is not sent.
      const hopSource = dialog.getByLabel(/跳间不限制下游源 IP/);
      await expect(hopSource).toHaveCount(0);
      await dialog.getByLabel("隧道类型").selectOption("tunnel");
      await expect(hopSource).toBeVisible();
      await expect(hopSource).not.toBeChecked();
      await hopSource.check();
      await dialog.getByLabel("隧道类型").selectOption("port_forward");
      await expect(hopSource).toHaveCount(0);
      const admission = dialog.getByLabel(
        "停止接纳新配置（已有中转与续权益不受影响）",
      );
      await expect(admission).not.toBeChecked();
      await admission.check();
      await dialog.getByLabel("权益等级").selectOption("3");
      await dialog
        .getByRole("button", { name: "保存隧道", exact: true })
        .click();
      await expect
        .poll(() => writes.filter((item) => item.method === "PUT").length)
        .toBe(1);
      const update = writes.find((item) => item.method === "PUT");
      assert.equal(update.path, "/api/admin/routes/route-jp");
      assert.equal(update.body.level, 3);
      assert.equal(update.body.admissionsClosed, true);
      assert.equal(update.body.allowAnyFrontSource, false);
      assert.equal(update.body.allowAnyHopSource, false);
      assert.deepEqual(update.body.lineInfo, {
        mode: "split",
        outbound: { telecom: "163" },
        return: { mobile: "CMIN2" },
      });

      // A tunnel reads, shows and sends its hop switch.
      await expect(dialog).toHaveCount(0);
      await secondRow
        .getByRole("button", { name: "编辑", exact: true })
        .click();
      const syncBilling = dialog.getByLabel(/同步更新已有规则计费/);
      const multiplier = dialog.getByLabel("流量倍率");
      const mode = dialog.getByRole("combobox", { name: "流量计算", exact: true });
      await expect(syncBilling).toBeDisabled();
      await expect(dialog.getByText(/仅在本次修改流量计算方式或倍率后可选/)).toBeVisible();
      await multiplier.fill("2");
      await syncBilling.check();
      await multiplier.fill("1.000");
      await expect(syncBilling).toBeDisabled();
      await expect(syncBilling).not.toBeChecked();
      await mode.selectOption("upload");
      await expect(syncBilling).toBeEnabled();
      await expect(syncBilling).not.toBeChecked();
      await syncBilling.check();
      await mode.selectOption("both");
      await expect(syncBilling).toBeDisabled();
      await expect(syncBilling).not.toBeChecked();
      const tunnelHops = dialog.getByLabel(/跳间不限制下游源 IP/);
      await expect(tunnelHops).toBeVisible();
      await expect(tunnelHops).toBeChecked();
      await expect(
        dialog.getByLabel(/前置模式不限制入口源 IP/),
      ).not.toBeChecked();
      await tunnelHops.uncheck();
      // A tunnel without a description opens as 不显示; 专线 shows fixed text.
      await expect(dialog.getByRole("radio", { name: "不显示" })).toBeChecked();
      await dialog.getByText("③ 专线").click();
      await expect(dialog.locator(".carrier-grid .fixed")).toHaveText([
        "不通公网",
        "不通公网",
        "不通公网",
      ]);
      await dialog
        .getByRole("button", { name: "保存隧道", exact: true })
        .click();
      await expect
        .poll(() => writes.filter((item) => item.method === "PUT").length)
        .toBe(2);
      const tunnelUpdate = writes.filter((item) => item.method === "PUT")[1];
      assert.equal(tunnelUpdate.path, "/api/admin/routes/route-us");
      assert.equal(tunnelUpdate.body.type, "tunnel");
      assert.equal(tunnelUpdate.body.applyBillingToExisting, false);
      assert.equal(tunnelUpdate.body.allowAnyHopSource, false);
      assert.equal(tunnelUpdate.body.allowAnyFrontSource, false);
      assert.deepEqual(tunnelUpdate.body.lineInfo, { mode: "private" });
      await expect(dialog).toHaveCount(0);
      await row.getByRole("button", { name: "迁移规则" }).click();
      const target = dialog.getByLabel("目标线路");
      await target.selectOption("route-us");
      await expect(dialog).toContainText("迁移后仅提供 TCP");
      await expect(dialog).toContainText("udp-active");
      await expect(dialog).not.toContainText("udp-paused");
      const batches = () => writes.filter((r) => r.path.endsWith("/migrate-rules"));
      const submit = async (name, n) => {
        await dialog.getByRole("button", { name }).click();
        await expect.poll(() => batches().length).toBe(n);
        await expect(dialog.getByText("test-pair")).toBeVisible();
        await expect(target).toBeEnabled();
        return batches()[n - 1].body.migrationId;
      };
      const id = await submit("开始迁移", 1);
      assert.equal(await submit("刷新当前批次进度", 2), id);
      const grace = dialog.getByLabel(/旧规则过渡时长/);
      await grace.fill("");
      await grace.pressSequentially("24");
      await expect(grace).toHaveValue("24");
      await expect(grace).toBeFocused();
      await expect(dialog.getByText("test-pair")).toHaveCount(0);
      const changed = await submit("开始迁移", 3);
      assert.notEqual(changed, id);
      await dialog.getByRole("button", { name: "重新发起新批次" }).click();
      assert.notEqual(await submit("开始迁移", 4), changed);
      await target.selectOption("");
      await expect(dialog.getByText("test-pair")).toHaveCount(0);
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);

test(
  "port_forward -> tunnel populates stage defaults and billing sync retains intent until restored",
  { timeout: 30000 },
  async () => {
    const compiled = await build({
      stdin: {
        contents: `
          import React from 'react';
          import {createRoot} from 'react-dom/client';
          import './app.css';
          import {RouteBuilder} from './tunnels';
          createRoot(document.getElementById('fixture')).render(React.createElement(RouteBuilder));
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
      viewport: { width: 1440, height: 1000 },
    });
    const writes = [],
      errors = [];
    page.on("pageerror", (error) => errors.push(error.message));
    const pfRoute = {
      id: "route-pf",
      name: "直连转隧道",
      order: 1,
      level: 1,
      type: "port_forward",
      trafficMode: "both",
      trafficMultiplierPermille: 1000,
      entryAgentId: "agent-entry",
      entryAddresses: [],
      entryAuto: true,
      addressPreference: "",
      hops: null,
      exit: { agentIds: null, protocol: "", strategy: "", connectIp: "" },
      requireFront: false,
      allowAnyFrontSource: false,
      allowAnyHopSource: false,
      enabled: true,
      online: true,
      rateMbps: 10,
    };
    const tcpTunnelRoute = {
      ...pfRoute,
      id: "route-tcp",
      name: "已有TCP隧道",
      order: 2,
      type: "tunnel",
      addressPreference: "auto",
      hops: [],
      exit: {
        agentIds: ["agent-exit"],
        protocol: "tcp",
        strategy: "fifo",
        connectIp: "",
      },
    };
    await page.route("**/*", async (requestRoute) => {
      const request = requestRoute.request(),
        url = new URL(request.url());
      if (url.origin !== base) return requestRoute.abort();
      if (url.pathname === "/")
        return requestRoute.fulfill({
          contentType: "text/html",
          body: '<div id="fixture"></div>',
        });
      if (url.pathname === "/api/admin/routes" && request.method() === "GET")
        return requestRoute.fulfill({
          json: { routes: [pfRoute, tcpTunnelRoute] },
        });
      if (
        url.pathname === "/api/admin/relay-agents" &&
        request.method() === "GET"
      )
        return requestRoute.fulfill({
          json: {
            agents: [
              {
                id: "agent-entry",
                name: "入口节点",
                address: "198.51.100.10",
                online: true,
              },
              {
                id: "agent-exit",
                name: "出口节点",
                address: "198.51.100.20",
                online: true,
              },
            ],
          },
        });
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

      // 1. Switch port_forward (with null agentIds/hops and empty protocol/strategy)
      // to tunnel: defaults populate cleanly and only picking exit node submits valid data.
      await page
        .getByRole("row")
        .filter({ hasText: "直连转隧道" })
        .getByRole("button", { name: "编辑", exact: true })
        .click();
      const dialog = page.getByRole("dialog");
      await dialog.getByLabel("隧道类型").selectOption("tunnel");
      const exitSection = dialog.locator("section", { hasText: "出口配置" });
      await expect(exitSection.getByRole("combobox", { name: "协议" })).toHaveValue("tls");
      await expect(exitSection.getByRole("combobox", { name: "负载策略" })).toHaveValue("round");
      await exitSection.getByRole("combobox", { name: "节点" }).selectOption("agent-exit");
      await dialog.getByRole("button", { name: "保存隧道", exact: true }).click();
      await expect
        .poll(() =>
          writes.filter((w) => w.path === "/api/admin/routes/route-pf" && w.method === "PUT").length,
        )
        .toBe(1);
      const pfPreview = writes.find(
        (w) => w.path === "/api/admin/routes/route-pf/preview-save",
      );
      const pfSave = writes.find(
        (w) => w.path === "/api/admin/routes/route-pf" && w.method === "PUT",
      );
      assert.equal(pfPreview.body.exit.protocol, "tls");
      assert.equal(pfPreview.body.exit.strategy, "round");
      assert.deepEqual(pfPreview.body.hops, []);
      assert.equal(pfSave.body.exit.protocol, "tls");
      assert.equal(pfSave.body.exit.strategy, "round");
      assert.deepEqual(pfSave.body.exit.agentIds, ["agent-exit"]);
      assert.deepEqual(pfSave.body.hops, []);
      await expect(dialog).toHaveCount(0);

      // 2. Existing tunnel preserves explicit "tcp"/"fifo" and retains billing sync
      // intent across temporarily cleared multiplier "", clearing only on restoration.
      await page
        .getByRole("row")
        .filter({ hasText: "已有TCP隧道" })
        .getByRole("button", { name: "编辑", exact: true })
        .click();
      await expect(exitSection.getByRole("combobox", { name: "协议" })).toHaveValue("tcp");
      await expect(exitSection.getByRole("combobox", { name: "负载策略" })).toHaveValue("fifo");

      const syncBilling = dialog.getByLabel(/同步更新已有规则计费/);
      const multiplier = dialog.getByLabel("流量倍率");
      await expect(syncBilling).toBeDisabled();
      await multiplier.fill("2");
      await expect(syncBilling).toBeEnabled();
      await syncBilling.check();
      await expect(syncBilling).toBeChecked();

      // Clear input before typing 0.5: intent must survive the temporarily empty value.
      await multiplier.fill("");
      await expect(syncBilling).toBeDisabled();
      await expect(syncBilling).not.toBeChecked();
      await multiplier.fill("0.5");
      await expect(syncBilling).toBeEnabled();
      await expect(syncBilling).toBeChecked();

      await dialog.getByRole("button", { name: "保存隧道", exact: true }).click();
      await expect
        .poll(() =>
          writes.filter((w) => w.path === "/api/admin/routes/route-tcp" && w.method === "PUT").length,
        )
        .toBe(1);
      const tcpSave1 = writes.find(
        (w) => w.path === "/api/admin/routes/route-tcp" && w.method === "PUT",
      );
      assert.equal(tcpSave1.body.trafficMultiplierPermille, 500);
      assert.equal(tcpSave1.body.applyBillingToExisting, true);
      assert.equal(tcpSave1.body.exit.protocol, "tcp");
      assert.equal(tcpSave1.body.exit.strategy, "fifo");
      await expect(dialog).toHaveCount(0);

      // 3. Restoring to original (1 / 1.000) clears sync intent so re-editing does not auto-check it.
      await page
        .getByRole("row")
        .filter({ hasText: "已有TCP隧道" })
        .getByRole("button", { name: "编辑", exact: true })
        .click();
      await multiplier.fill("2");
      await syncBilling.check();
      await multiplier.fill("1.000");
      await expect(syncBilling).toBeDisabled();
      await expect(syncBilling).not.toBeChecked();
      await multiplier.fill("0.5");
      await expect(syncBilling).toBeEnabled();
      await expect(syncBilling).not.toBeChecked();
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);
