import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";

// Synthetic API interception against the real local built web bundle only.
const base = process.env.MSBOOST_TEST_URL || "http://127.0.0.1:8080";
assert.match(base, /^http:\/\/(127\.0\.0\.1|localhost):\d+$/);

test(
  "ordering and layout: right-grouped header actions, compact filterbar checkbox, and drag-and-drop row reordering",
  { timeout: 120000 },
  async (t) => {
    const browser = await chromium.launch({
      headless: true,
      ...(process.platform === "win32" ? { channel: "chrome" } : {}),
    });

    let agents = [
      {
        id: "ag-1",
        name: "广港ix",
        address: "198.51.100.11",
        enabled: true,
        online: true,
        controlStatus: "online",
        lifecycle: "管理连接正常",
        version: "v2.20.0",
        lastSeen: Date.now(),
        order: 1,
      },
      {
        id: "ag-2",
        name: "dmithus780",
        address: "198.51.100.12",
        enabled: true,
        online: true,
        controlStatus: "online",
        lifecycle: "管理连接正常",
        version: "v2.20.0",
        lastSeen: Date.now(),
        order: 2,
      },
      {
        id: "ag-3",
        name: "jpggv",
        address: "198.51.100.13",
        enabled: true,
        online: true,
        controlStatus: "online",
        lifecycle: "管理连接正常",
        version: "v2.20.0",
        lastSeen: Date.now(),
        order: 3,
      },
    ];
    let executors = [
      {
        id: "ex-1",
        name: "执行机 A",
        ip: "198.51.100.21",
        status: "active",
        online: true,
        slots: 2,
        activeTasks: 0,
        version: "v2.20.0",
        lastSeenAt: Date.now(),
        order: 1,
      },
      {
        id: "ex-2",
        name: "执行机 B",
        ip: "198.51.100.22",
        status: "active",
        online: true,
        slots: 2,
        activeTasks: 0,
        version: "v2.20.0",
        lastSeenAt: Date.now(),
        order: 2,
      },
    ];
    let routes = [
      {
        id: "rt-1",
        name: "广港专线",
        level: 1,
        type: "port_forward",
        entryAgentId: "ag-1",
        entryAddress: "198.51.100.11",
        entryAuto: true,
        hops: [],
        exit: { agentIds: [], protocol: "tcp", strategy: "round" },
        enabled: true,
        online: true,
        availability: "ready",
        trafficMode: "both",
        trafficMultiplierPermille: 1000,
        order: 1,
      },
      {
        id: "rt-2",
        name: "沪日专线",
        level: 2,
        type: "port_forward",
        entryAgentId: "ag-2",
        entryAddress: "198.51.100.12",
        entryAuto: true,
        hops: [],
        exit: { agentIds: [], protocol: "tcp", strategy: "round" },
        enabled: true,
        online: true,
        availability: "ready",
        trafficMode: "both",
        trafficMultiplierPermille: 1000,
        order: 2,
      },
      {
        id: "rt-3",
        name: "美西优化",
        level: 3,
        type: "port_forward",
        entryAgentId: "ag-3",
        entryAddress: "198.51.100.13",
        entryAuto: true,
        hops: [],
        exit: { agentIds: [], protocol: "tcp", strategy: "round" },
        enabled: true,
        online: true,
        availability: "ready",
        trafficMode: "both",
        trafficMultiplierPermille: 1000,
        order: 3,
      },
    ];

    const reorderCalls = [];

    function applyByIDs(list, ids) {
      const map = new Map(list.map((item) => [item.id, item]));
      return ids
        .map((id, i) => (map.has(id) ? { ...map.get(id), order: i + 1 } : null))
        .filter(Boolean);
    }

    const page = await browser.newPage({
      baseURL: base,
      viewport: { width: 1440, height: 960 },
    });
    page.setDefaultTimeout(7000);
    const pageErrors = [];
    page.on("pageerror", (err) => pageErrors.push(err.message));

    await page.route("**/*", async (route) => {
      const req = route.request();
      const url = new URL(req.url());
      if (url.origin !== base) return route.abort();
      if (!url.pathname.startsWith("/api/")) return route.continue();
      const now = Date.now();
      if (url.pathname === "/api/me") {
        return route.fulfill({
          json: {
            user: {
              id: "admin-1",
              email: "10000001@qq.com",
              role: "admin",
              status: "active",
              emailVerifiedAt: now - 3600000,
              balanceCents: 1000,
              expiresAt: now + 86400000,
              trafficTotal: 100 * 1e9,
              trafficUsed: 0,
              rateMbps: 100,
            },
            csrfToken: "synthetic-csrf",
          },
        });
      }
      if (url.pathname === "/api/settings") {
        return route.fulfill({ json: { settings: {} } });
      }
      if (url.pathname === "/api/admin/overview") {
        return route.fulfill({ json: { counts: {}, alerts: [], recent: {} } });
      }
      if (url.pathname === "/api/admin/user-rules") {
        return route.fulfill({ json: { rules: [] } });
      }
      if (url.pathname === "/api/admin/relay-agents" && req.method() === "GET") {
        return route.fulfill({
          json: {
            agents,
            agentUpgrade: {
              settings: { enabled: false, batchEnabled: false },
              panelVersion: "v2.20.0",
              targetVersion: "v2.20.0",
              panelEligible: true,
            },
          },
        });
      }
      if (
        url.pathname === "/api/admin/relay-agents/order" &&
        req.method() === "PUT"
      ) {
        const body = req.postDataJSON();
        reorderCalls.push({ endpoint: url.pathname, ids: body.ids });
        agents = applyByIDs(agents, body.ids);
        return route.fulfill({ json: { ok: true, ids: body.ids } });
      }
      if (url.pathname === "/api/admin/executors" && req.method() === "GET") {
        return route.fulfill({
          json: {
            executors,
            agentUpgrade: {
              settings: { enabled: false, batchEnabled: false },
              panelVersion: "v2.20.0",
              targetVersion: "v2.20.0",
              panelEligible: true,
            },
          },
        });
      }
      if (
        url.pathname === "/api/admin/executors/order" &&
        req.method() === "PUT"
      ) {
        const body = req.postDataJSON();
        reorderCalls.push({ endpoint: url.pathname, ids: body.ids });
        executors = applyByIDs(executors, body.ids);
        return route.fulfill({ json: { ok: true, ids: body.ids } });
      }
      if (url.pathname === "/api/admin/routes" && req.method() === "GET") {
        return route.fulfill({ json: { routes } });
      }
      if (
        url.pathname === "/api/admin/routes/order" &&
        req.method() === "PUT"
      ) {
        const body = req.postDataJSON();
        reorderCalls.push({ endpoint: url.pathname, ids: body.ids });
        routes = applyByIDs(routes, body.ids);
        return route.fulfill({ json: { ok: true, ids: body.ids } });
      }
      return route.fulfill({ json: {} });
    });

    try {
      await t.test("Nodes header actions grouped on right and filterbar checkbox is compact", async () => {
        await page.goto("/#agents");
        await expect(page.locator("tbody tr")).toHaveCount(3);

        const cleanupBtn = page.getByRole("button", { name: "本机清理说明" });
        const addBtn = page.getByRole("button", { name: "新增" });
        await expect(cleanupBtn).toBeVisible();
        await expect(addBtn).toBeVisible();

        const cleanupBox = await cleanupBtn.boundingBox();
        const addBox = await addBtn.boundingBox();
        assert.ok(cleanupBox && addBox);
        const buttonGap = addBox.x - (cleanupBox.x + cleanupBox.width);
        assert.ok(
          buttonGap >= 0 && buttonGap <= 24,
          `expected cleanup and add buttons grouped closely on right, got gap=${buttonGap}px`,
        );
        assert.ok(
          cleanupBox.x > 800,
          `expected cleanup button grouped on the right half, got x=${cleanupBox.x}`,
        );

        const checkbox = page.locator('.filterbar .check input[type="checkbox"]');
        const labelSpan = page.locator(".filterbar .check span");
        const cbBox = await checkbox.boundingBox();
        const lblBox = await labelSpan.boundingBox();
        assert.ok(cbBox && lblBox);
        assert.ok(
          cbBox.width <= 28,
          `expected compact checkbox width <= 28px, got ${cbBox.width}px`,
        );
        const cbGap = lblBox.x - (cbBox.x + cbBox.width);
        assert.ok(
          cbGap >= 0 && cbGap <= 24,
          `expected checkbox right next to label (gap <= 24px), got ${cbGap}px`,
        );
      });

      await t.test("Nodes drag-and-drop via handle persists, row text stays selectable, and external text drop is ignored", async () => {
        const rows = page.locator("tbody tr");
        await expect(rows.nth(0)).toContainText("广港ix");
        await expect(rows.nth(2)).toContainText("jpggv");

        // Rows themselves are not draggable so users can select and copy IPs/names.
        assert.equal(await rows.nth(0).getAttribute("draggable"), null);

        // External text/plain drop (e.g. dragging selected "2" onto row 0) must not reorder.
        const callsBeforeDrop = reorderCalls.length;
        await rows.nth(0).evaluate((tr) => {
          const dt = new DataTransfer();
          dt.setData("text/plain", "2");
          tr.dispatchEvent(new DragEvent("dragover", { bubbles: true, cancelable: true, dataTransfer: dt }));
          tr.dispatchEvent(new DragEvent("drop", { bubbles: true, cancelable: true, dataTransfer: dt }));
        });
        await expect(rows.nth(0)).toContainText("广港ix");
        assert.equal(reorderCalls.length, callsBeforeDrop);

        await rows.nth(2).locator("[data-drag-handle]").dragTo(rows.nth(0));
        await expect(rows.nth(0)).toContainText("jpggv");
        await expect(rows.nth(1)).toContainText("广港ix");
        await expect(rows.nth(2)).toContainText("dmithus780");

        const agentCall = reorderCalls.find(
          (c) => c.endpoint === "/api/admin/relay-agents/order",
        );
        assert.deepEqual(agentCall?.ids, ["ag-3", "ag-1", "ag-2"]);

        // Searching disables the drag handle while filtered.
        const searchInput = page.getByRole("searchbox", { name: "搜索节点" });
        await searchInput.fill("jpggv");
        await expect(page.locator("tbody tr")).toHaveCount(1);
        assert.equal(
          await page.locator("tbody tr").first().locator("[data-drag-handle]").getAttribute("draggable"),
          "false",
        );
        await searchInput.fill("");
        await expect(page.locator("tbody tr")).toHaveCount(3);
      });

      await t.test("Executors header actions grouped and drag-and-drop reorder persists", async () => {
        await page.goto("/#executors");
        await expect(page.locator("tbody tr")).toHaveCount(2);

        const cleanupBtn = page.getByRole("button", { name: "本机清理说明" });
        const addBtn = page.getByRole("button", { name: "新增" });
        const cleanupBox = await cleanupBtn.boundingBox();
        const addBox = await addBtn.boundingBox();
        assert.ok(cleanupBox && addBox);
        const gap = addBox.x - (cleanupBox.x + cleanupBox.width);
        assert.ok(
          gap >= 0 && gap <= 24,
          `executors header gap should be <= 24px, got ${gap}px`,
        );

        const rows = page.locator("tbody tr");
        await expect(rows.nth(0)).toContainText("执行机 A");
        await rows.nth(1).locator("[data-drag-handle]").dragTo(rows.nth(0));
        await expect(rows.nth(0)).toContainText("执行机 B");
        await expect(rows.nth(1)).toContainText("执行机 A");

        const execCall = reorderCalls.find(
          (c) => c.endpoint === "/api/admin/executors/order",
        );
        assert.deepEqual(execCall?.ids, ["ex-2", "ex-1"]);
      });

      await t.test("Tunnels drag-and-drop reorder persists alongside up/down buttons", async () => {
        await page.goto("/#routes");
        await expect(page.locator("tbody tr")).toHaveCount(3);

        const rows = page.locator("tbody tr");
        await expect(rows.nth(0)).toContainText("广港专线");
        await expect(rows.nth(2)).toContainText("美西优化");

        await rows.nth(2).locator("[data-drag-handle]").dragTo(rows.nth(0));
        await expect(rows.nth(0)).toContainText("美西优化");
        await expect(rows.nth(1)).toContainText("广港专线");
        await expect(rows.nth(2)).toContainText("沪日专线");

        const routeCall = reorderCalls.find(
          (c) => c.endpoint === "/api/admin/routes/order",
        );
        assert.deepEqual(routeCall?.ids, ["rt-3", "rt-1", "rt-2"]);
        await expect(page.getByRole("button", { name: "下移 美西优化" })).toBeVisible();
      });

      await t.test("Mobile 375px layout keeps compact checkbox, zero overflow, and valid data-labels", async () => {
        await page.setViewportSize({ width: 375, height: 812 });
        await page.goto("/#agents");
        await expect(page.locator("tbody tr")).toHaveCount(3);

        const metrics = await page.evaluate(() => {
          const cb = document.querySelector('.filterbar .check input[type="checkbox"]');
          const badLabels = Array.from(document.querySelectorAll("td[data-label]"))
            .map((td) => td.getAttribute("data-label") || "")
            .filter((v) => v.includes("[object Object]"));
          return {
            overflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
            cbWidth: cb ? cb.getBoundingClientRect().width : -1,
            badLabels,
          };
        });
        assert.ok(metrics.overflow <= 1, `unexpected horizontal overflow: ${metrics.overflow}px`);
        assert.ok(metrics.cbWidth > 0 && metrics.cbWidth <= 28, `mobile checkbox stretched: ${metrics.cbWidth}px`);
        assert.deepEqual(metrics.badLabels, []);
      });

      assert.deepEqual(pageErrors, []);
    } finally {
      await browser.close();
    }
  },
);
