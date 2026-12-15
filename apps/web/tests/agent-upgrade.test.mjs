import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";

// Synthetic API interception against the real local built web bundle only.
// Uses RFC 5737 test addresses; never contacts external hosts or real accounts.
const base = process.env.MSBOOST_TEST_URL || "http://127.0.0.1:8080";
assert.match(base, /^http:\/\/(127\.0\.0\.1|localhost):\d+$/);

test(
  "v2.20.0 Agent one-click upgrade UI: settings, executor SSH/single/cancel/resolve, relay impact ack, sequential batch, audit labels & mobile data-labels",
  { timeout: 120000 },
  async () => {
    const browser = await chromium.launch({
      headless: true,
      ...(process.platform === "win32" ? { channel: "chrome" } : {}),
    });
    try {
      const page = await browser.newPage({
        baseURL: base,
        viewport: { width: 1440, height: 1000 },
      });
      page.setDefaultTimeout(7000);
      const errors = [];
      const unexpected = [];
      const calls = [];
      let nativeDialogSeen = false;
      page.on("pageerror", (e) => errors.push(e.message));
      page.on("dialog", async (d) => {
        nativeDialogSeen = true;
        await d.dismiss();
      });

      const now = Date.now();
      let upgradeSettings = { enabled: false, batchEnabled: false };
      let executors = [
        {
          id: "exec-1",
          name: "东京执行机 1",
          ip: "198.51.100.10",
          status: "active",
          online: true,
          relayPushEnabled: false,
          relayPriority: "normal",
          slots: 4,
          activeTasks: 1,
          version: "v2.20.0",
          lastSeenAt: now - 5000,
          upgradeSupported: true,
          upgradeAvailable: true,
        },
        {
          id: "exec-2",
          name: "大阪执行机 2",
          ip: "198.51.100.11",
          status: "active",
          online: true,
          relayPushEnabled: false,
          relayPriority: "normal",
          slots: 2,
          activeTasks: 0,
          version: "v2.20.0",
          lastSeenAt: now - 5000,
          upgradeSupported: true,
          upgradeAvailable: false,
          latestUpgrade: {
            requestId: "upg_unknown_001",
            role: "executor",
            agentId: "exec-2",
            agentName: "大阪执行机 2",
            fromVersion: "v2.20.0",
            targetVersion: "v2.20.1",
            state: "timeout_unknown",
            message: "升级进入安装阶段超过 10 分钟未收到终态回报；已保持派单与停站备份阻断",
            updatedAt: now - 60000,
          },
        },
        {
          id: "exec-legacy",
          name: "旧版执行机 3",
          ip: "198.51.100.12",
          status: "active",
          online: true,
          relayPushEnabled: false,
          relayPriority: "normal",
          slots: 2,
          activeTasks: 0,
          version: "v2.19.0",
          lastSeenAt: now - 5000,
          upgradeSupported: false,
          upgradeAvailable: false,
        },
      ];

      let relayBatch = null;
      let agents = [
        {
          id: "relay-1",
          name: "日本入口 A",
          address: "203.0.113.10",
          addresses: ["203.0.113.10"],
          online: true,
          enabled: true,
          version: "v2.20.0",
          controlStatus: "online",
          lifecycle: "已连接",
          lastSeen: now - 4000,
          enrollmentAllowed: false,
          accountingDegraded: false,
          upgradeSupported: true,
          upgradeAvailable: true,
        },
        {
          id: "relay-2",
          name: "新加坡出口 B",
          address: "203.0.113.20",
          addresses: ["203.0.113.20"],
          online: true,
          enabled: true,
          version: "v2.20.0",
          controlStatus: "online",
          lifecycle: "已连接",
          lastSeen: now - 4000,
          enrollmentAllowed: false,
          accountingDegraded: false,
          upgradeSupported: true,
          upgradeAvailable: true,
        },
        {
          id: "relay-degraded",
          name: "降级节点 C",
          address: "203.0.113.30",
          addresses: ["203.0.113.30"],
          online: true,
          enabled: true,
          version: "v2.20.0",
          controlStatus: "online",
          lifecycle: "已连接",
          lastSeen: now - 4000,
          enrollmentAllowed: false,
          accountingDegraded: true,
          upgradeSupported: true,
          upgradeAvailable: false,
        },
      ];

      const routes = [
        {
          id: "route-1",
          name: "日新专线",
          entryAgentId: "relay-1",
          hops: [],
          exit: { agentIds: ["relay-2"] },
        },
      ];
      const rules = [
        {
          id: "rule-1",
          segments: [{ agentId: "relay-1" }, { agentId: "relay-2" }],
        },
        {
          id: "rule-2",
          segments: [{ agentId: "relay-1" }],
          retiringSegments: [{ agentId: "relay-2" }],
        },
        {
          id: "rule-3",
          migration: { pendingSegments: [{ agentId: "relay-2" }, { agentId: "relay-2" }] },
        },
      ];

      await page.route("**/*", async (route) => {
        const req = route.request();
        const url = new URL(req.url());
        if (url.origin !== base) {
          unexpected.push("external " + url.href);
          return route.abort();
        }
        if (!url.pathname.startsWith("/api/")) return route.continue();
        const key = `${req.method()} ${url.pathname}`;

        if (url.pathname === "/api/me") {
          return route.fulfill({
            json: {
              user: {
                id: "admin-1",
                email: "10000001@qq.com",
                role: "admin",
                status: "active",
              },
              csrfToken: "synthetic-csrf",
            },
          });
        }
        if (url.pathname === "/api/settings") {
          return route.fulfill({ json: { settings: { register: true, deploy: true, relay: true, dd: true } } });
        }
        if (url.pathname === "/api/public/launcher") {
          return route.fulfill({ json: { launcher: {}, localApp: {} } });
        }
        if (url.pathname === "/api/tickets") {
          return route.fulfill({ json: { tickets: [], unreadCount: 0 } });
        }
        if (url.pathname === "/api/admin/overview") {
          return route.fulfill({ json: {} });
        }
        if (key === "GET /api/admin/settings") {
          return route.fulfill({
            json: {
              settings: {
                register: true,
                agentUpgrade: upgradeSettings,
              },
            },
          });
        }
        if (key === "PUT /api/admin/settings") {
          const body = req.postDataJSON();
          calls.push({ key, body });
          if (body.agentUpgrade) {
            upgradeSettings = {
              enabled: !!body.agentUpgrade.enabled,
              batchEnabled: !!body.agentUpgrade.enabled && !!body.agentUpgrade.batchEnabled,
            };
          }
          return route.fulfill({ json: { ok: true, settings: { agentUpgrade: upgradeSettings } } });
        }
        if (key === "GET /api/admin/agent-upgrades") {
          return route.fulfill({
            json: {
              settings: upgradeSettings,
              panelVersion: "v2.20.1",
              targetVersion: "v2.20.1",
              panelEligible: true,
              upgrades: executors
                .filter((e) => e.latestUpgrade)
                .map((e) => e.latestUpgrade),
              batches: relayBatch ? [relayBatch] : [],
            },
          });
        }
        if (key === "GET /api/admin/executors") {
          return route.fulfill({
            json: {
              executors,
              agentUpgrade: {
                settings: upgradeSettings,
                panelVersion: "v2.20.1",
                targetVersion: "v2.20.1",
                panelEligible: true,
                activeBatch: null,
              },
            },
          });
        }
        if (key === "GET /api/admin/gost-mirrors") {
          return route.fulfill({ json: { mirrors: [] } });
        }
        if (key === "GET /api/admin/gost-download-stats") {
          return route.fulfill({ json: { summary: [], records: [] } });
        }
        if (key === "POST /api/admin/executors/exec-1/upgrade") {
          calls.push({ key, body: req.postDataJSON() });
          executors = executors.map((e) =>
            e.id === "exec-1"
              ? {
                  ...e,
                  upgradeAvailable: false,
                  latestUpgrade: {
                    requestId: "upg_exec_1",
                    role: "executor",
                    agentId: "exec-1",
                    agentName: e.name,
                    fromVersion: "v2.20.0",
                    targetVersion: "v2.20.1",
                    state: "draining",
                    activeTasks: 1,
                    message: "正在等待执行机在跑任务结束",
                    updatedAt: Date.now(),
                  },
                }
              : e,
          );
          return route.fulfill({ json: { upgrade: executors[0].latestUpgrade } });
        }
        if (key === "POST /api/admin/agent-upgrades/executor/exec-1/cancel") {
          calls.push({ key, body: req.postDataJSON() });
          executors = executors.map((e) =>
            e.id === "exec-1"
              ? {
                  ...e,
                  upgradeAvailable: true,
                  latestUpgrade: {
                    ...e.latestUpgrade,
                    state: "cancelled",
                    message: "管理员已取消本次升级",
                  },
                }
              : e,
          );
          return route.fulfill({ json: { upgrade: executors[0].latestUpgrade } });
        }
        if (key === "POST /api/admin/agent-upgrades/executor/exec-2/resolve") {
          const body = req.postDataJSON();
          calls.push({ key, body });
          executors = executors.map((e) =>
            e.id === "exec-2"
              ? {
                  ...e,
                  upgradeAvailable: true,
                  latestUpgrade: {
                    ...e.latestUpgrade,
                    state: "failed",
                    message: "管理员核实后解除未知阻塞：" + (body.note || ""),
                  },
                }
              : e,
          );
          return route.fulfill({ json: { upgrade: executors[1].latestUpgrade } });
        }
        if (key === "GET /api/admin/relay-agents") {
          return route.fulfill({
            json: {
              agents,
              agentUpgrade: {
                settings: upgradeSettings,
                panelVersion: "v2.20.1",
                targetVersion: "v2.20.1",
                panelEligible: true,
                activeBatch: relayBatch,
              },
            },
          });
        }
        if (key === "GET /api/admin/routes") {
          return route.fulfill({ json: { routes } });
        }
        if (key === "GET /api/admin/user-rules") {
          return route.fulfill({ json: { rules } });
        }
        if (key === "POST /api/admin/relay-agents/relay-1/upgrade") {
          const body = req.postDataJSON();
          calls.push({ key, body });
          agents = agents.map((a) =>
            a.id === "relay-1"
              ? {
                  ...a,
                  upgradeAvailable: false,
                  latestUpgrade: {
                    requestId: "upg_relay_1",
                    role: "relay",
                    agentId: "relay-1",
                    agentName: a.name,
                    fromVersion: "v2.20.0",
                    targetVersion: "v2.20.1",
                    state: "installing",
                    message: "节点正在安装并重启验收",
                    updatedAt: Date.now(),
                  },
                }
              : a,
          );
          return route.fulfill({ json: { upgrade: agents[0].latestUpgrade } });
        }
        if (key === "POST /api/admin/agent-upgrades/batch") {
          const body = req.postDataJSON();
          calls.push({ key, body });
          relayBatch = {
            id: "bat-1",
            role: body.role,
            targetVersion: "v2.20.1",
            currentAgentId: body.agentIds[0],
            queue: body.agentIds.slice(1),
            completed: [],
            failedAgentId: body.agentIds[0],
            status: "paused",
            pauseReason: "签名校验失败，已自动回滚至 v2.20.0",
            acknowledgeRestart: !!body.acknowledgeRestart,
          };
          return route.fulfill({ json: { batch: relayBatch } });
        }
        if (key === "POST /api/admin/agent-upgrades/batches/bat-1/resume") {
          const body = req.postDataJSON();
          calls.push({ key, body });
          if (!body.confirmCompletedAgentId) {
            agents[0] = { ...agents[0], version: "v2.20.1", upgradeAvailable: false };
            relayBatch = { ...relayBatch, pauseReason: "已上报目标版本，待人工核实" };
            return route.fulfill({ json: { batch: relayBatch } });
          }
          relayBatch = {
            ...relayBatch,
            status: "running",
            failedAgentId: "",
            completed: ["relay-1"],
            currentAgentId: "relay-2",
            queue: [],
            pauseReason: "",
          };
          return route.fulfill({ json: { batch: relayBatch } });
        }
        if (key === "POST /api/admin/agent-upgrades/batches/bat-1/cancel") {
          calls.push({ key, body: req.postDataJSON() });
          relayBatch = {
            ...relayBatch,
            status: "cancelled",
            queue: [],
          };
          return route.fulfill({ json: { batch: relayBatch } });
        }
        if (key === "GET /api/admin/audit") {
          return route.fulfill({
            json: {
              total: 4,
              events: [
                { createdAt: now - 1000, source: "commerce", action: "agent_upgrade.start", actorEmail: "10000001@qq.com", target: "executor:exec-1 v2.20.0->v2.20.1" },
                { createdAt: now - 2000, source: "commerce", action: "agent_upgrade.resolve", actorEmail: "10000001@qq.com", target: "executor:exec-2 upg_unknown_001->failed" },
                { createdAt: now - 3000, source: "commerce", action: "agent_upgrade.batch", actorEmail: "10000001@qq.com", target: "relay:bat-1 v2.20.1" },
                { createdAt: now - 4000, source: "commerce", action: "agent_upgrade.result", actorEmail: "relay:relay-1", target: "relay:relay-1 succeeded v2.20.1" },
              ],
            },
          });
        }
        unexpected.push(`${req.method()} ${url.pathname}${url.search}`);
        return route.fulfill({ status: 500, json: { error: "Unexpected fixture path" } });
      });

      // 1. Settings -> Agent 一键升级 (default OFF -> enable single + batch)
      await page.goto("/#settings");
      await page.getByRole("button", { name: "Agent 一键升级" }).click();
      await expect(page.locator("main")).toContainText("v2.20.1");
      const singleToggle = page.getByLabel(/开启单台 Agent 面板一键升级/);
      const batchToggle = page.getByLabel(/开启批量顺序升级/);
      await expect(singleToggle).not.toBeChecked();
      await expect(batchToggle).toBeDisabled();
      await singleToggle.check();
      await expect(batchToggle).toBeEnabled();
      await batchToggle.check();
      await page.getByRole("button", { name: "保存", exact: true }).click();
      await expect(page.locator("main")).toContainText("Agent 一键升级设置已保存");
      assert.deepEqual(calls[0], {
        key: "PUT /api/admin/settings",
        body: { agentUpgrade: { enabled: true, batchEnabled: true } },
      });

      // 2. Executors: SSH in-place upgrade modal, single upgrade, draining cancel, timeout_unknown resolve, legacy hint
      await page.locator(".sidebar").getByRole("button", { name: "控制执行机" }).click();
      const execTable = page.locator("table").first();
      await expect(execTable).toContainText("需先 SSH 原地升级至 v2.20.0+");
      await expect(execTable).toContainText("超时状态不明");

      // SSH in-place upgrade modal
      await execTable.locator("tbody tr").first().getByRole("button", { name: "SSH 原地升级" }).click();
      const sshDialog = page.getByRole("dialog");
      await expect(sshDialog).toContainText("--capability executor");
      await expect(sshDialog).toContainText("--upgrade-in-place");
      await expect(sshDialog).toContainText("--diagnose");
      await sshDialog.getByRole("button", { name: "关闭窗口" }).click();

      // Single executor upgrade -> transitions to draining -> cancel via ConfirmModal
      await execTable.locator("tbody tr").first().getByRole("button", { name: "一键升级" }).click();
      const execUpgradeDialog = page.getByRole("dialog");
      await expect(execUpgradeDialog).toContainText("v2.20.0");
      await expect(execUpgradeDialog).toContainText("v2.20.1");
      await expect(execUpgradeDialog).toContainText("1 / 4");
      await execUpgradeDialog.getByRole("button", { name: "开始一键升级" }).click();
      await expect(execTable).toContainText("排空中（剩 1 任务）");
      await execTable.locator("tbody tr").first().getByRole("button", { name: "取消升级" }).click();
      const cancelDialog = page.getByRole("dialog");
      await cancelDialog.getByRole("button", { name: "确认取消升级" }).click();
      await expect(execTable).toContainText("已取消");

      // Resolve timeout_unknown executor
      await execTable.locator("tbody tr").nth(1).getByRole("button", { name: "核实解除" }).click();
      const resolveDialog = page.getByRole("dialog");
      const resolveBtn = resolveDialog.getByRole("button", { name: "确认解除阻塞" });
      await expect(resolveBtn).toBeDisabled();
      await resolveDialog.getByLabel(/核实备注/).fill("已确认原版在线");
      await resolveDialog.getByLabel(/确认解除未知阻塞/).check();
      await expect(resolveBtn).toBeEnabled();
      await resolveBtn.click();
      await expect(execTable).toContainText("已确认原版在线");
      assert.deepEqual(
        calls.find((c) => c.key === "POST /api/admin/agent-upgrades/executor/exec-2/resolve")?.body,
        { confirm: "RESOLVE_AGENT_UPGRADE_UNKNOWN", note: "已确认原版在线" },
      );

      // 3. Relay Agents: sequential batch upgrade + pause banner + resume + cancel + single upgrade impact ack
      await page.locator(".sidebar").getByRole("button", { name: /^节点/ }).click();
      // Degraded node checkbox must be disabled
      await expect(page.getByLabel("选择升级 降级节点 C")).toBeDisabled();
      await expect(page.locator("table")).toContainText("受影响规则：3 条（含现役 1 条）");
      await page.getByLabel("选择升级 日本入口 A").check();
      await page.getByLabel("选择升级 新加坡出口 B").check();
      await page.getByRole("button", { name: "批量顺序升级（2）" }).click();
      const batchDialog = page.getByRole("dialog");
      const batchStartBtn = batchDialog.getByRole("button", { name: "开始批量顺序升级" });
      await expect(batchDialog).toContainText("共涉及 3 条用户中转规则");
      await expect(batchStartBtn).toBeDisabled();
      await batchDialog.getByLabel(/短暂中断现有连接/).check();
      await expect(batchStartBtn).toBeEnabled();
      await batchStartBtn.click();
      await expect(page.locator("main")).toContainText("批量顺序升级已暂停");
      await page.getByLabel("选择升级 日本入口 A").check();
      await expect(page.getByRole("button", { name: "批量顺序升级（1）" })).toBeDisabled();
      await expect(page.locator("main")).toContainText("签名校验失败，已自动回滚至 v2.20.0");
      await page.getByRole("button", { name: "重试失败节点并继续" }).click();
      const acknowledge = page.getByRole("button", { name: "确认已完成并继续" });
      await expect(acknowledge).toBeDisabled();
      await page.getByLabel(/已人工核实 日本入口 A 完成升级并正常运行/).check();
      await acknowledge.click();
      await expect(page.locator("main")).toContainText("批量顺序升级进行中");
      assert.deepEqual(calls.filter((c) => c.key.endsWith("/bat-1/resume")).map((c) => c.body),
        [{}, { confirmCompletedAgentId: "relay-1" }]);
      agents[0] = { ...agents[0], version: "v2.20.0", upgradeAvailable: true };
      await page.getByRole("button", { name: "取消剩余" }).click();
      const cancelBatchDialog = page.getByRole("dialog");
      await cancelBatchDialog.getByRole("button", { name: "确认取消剩余" }).click();
      await expect(page.locator("main")).not.toContainText("批量顺序升级进行中");

      // Single relay upgrade with impact counts & mandatory checkbox
      await page.locator("tbody tr").first().getByRole("button", { name: "一键升级" }).click();
      const relayDialog = page.getByRole("dialog");
      await expect(relayDialog).toContainText("1 条隧道");
      await expect(relayDialog).toContainText("2 条用户中转规则");
      const relayStartBtn = relayDialog.getByRole("button", { name: "开始一键升级" });
      await expect(relayStartBtn).toBeDisabled();
      await relayDialog.getByLabel(/现有连接将短暂中断/).check();
      await expect(relayStartBtn).toBeEnabled();
      await relayStartBtn.click();
      await expect(page.locator("table")).toContainText("安装重启中");
      assert.deepEqual(
        calls.find((c) => c.key === "POST /api/admin/relay-agents/relay-1/upgrade")?.body,
        { acknowledgeRestart: true },
      );

      // Mobile 375px check with batch checkbox column rendered: no [object Object] data-label & no overflow
      await page.setViewportSize({ width: 375, height: 812 });
      const badLabels = await page.evaluate(() =>
        [...document.querySelectorAll("td[data-label]")].filter((td) =>
          String(td.getAttribute("data-label")).includes("[object"),
        ).length,
      );
      assert.equal(badLabels, 0);
      assert.equal(
        await page.evaluate(() => document.documentElement.scrollWidth > innerWidth),
        false,
        "agents page with batch column overflows at 375px",
      );

      // 4. Audit log Chinese labels
      await page.setViewportSize({ width: 1440, height: 1000 });
      await page.locator(".sidebar").getByRole("button", { name: "系统审计日志" }).click();
      await expect(page.locator("table")).toContainText("发起 Agent 一键升级");
      await expect(page.locator("table")).toContainText("人工核实解除升级阻塞");
      await expect(page.locator("table")).toContainText("发起 Agent 批量顺序升级");
      await expect(page.locator("table")).toContainText("Agent 升级终态回报");

      assert.equal(nativeDialogSeen, false, "new upgrade flows must not invoke native window.confirm");
      assert.deepEqual(unexpected, []);
      assert.deepEqual(errors, []);
    } finally {
      await browser.close();
    }
  },
);
