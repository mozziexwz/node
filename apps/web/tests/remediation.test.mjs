import { test, before, after } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";
import { readFile } from "node:fs/promises";

let browser, script;
before(async () => {
  const bundle = await build({
    stdin: {
      contents: `
   import React from 'react';
   import {createRoot} from 'react-dom/client';
   import {Settings,AdminRules} from './admin';
   import {Plans,Routes} from './business';
   import {AdjustCode,RevokeCode} from './relay-code';
   import {Tickets} from './content';
   import {TasksPage} from './tools';
   import {downloadFile} from './api';
   window.downloadFile=downloadFile;
   const Component = {Settings,Plans,AdminRules,AdjustCode,RevokeCode,Tickets,Routes,TasksPage}[location.pathname.slice(1)];
   const code={id:'legacy',maxUses:10,usedCount:2,expiresAt:Date.now()+3600000,maxExpiresAt:Date.now()+7200000,relays:2};
   function Fixture(){
    const [,refresh]=React.useReducer(i=>i+1,0);
    return <Component onRefresh={refresh} user={{emailVerifiedAt:1}} code={code} settings={{relayCodes:{maxUses:5}}} onDone={()=>{}} onClose={()=>{}}/>;
   }
   if(Component)createRoot(document.getElementById('app')).render(<Fixture/>);
  `,
      resolveDir: fileURLToPath(new URL("../src/", import.meta.url)),
      loader: "jsx",
    },
    plugins: [
      {
        name: "dialog-fixture",
        setup(b) {
          b.onLoad({ filter: /relay-code\.tsx$/ }, async ({ path }) => ({
            loader: "tsx",
            contents:
              (await readFile(path, "utf8")) +
              "\nexport {AdjustCode, RevokeCode};",
          }));
        },
      },
    ],
    bundle: true,
    write: false,
    outdir: "in-memory",
    format: "iife",
    platform: "browser",
  });
  script = bundle.outputFiles.find((f) => f.path.endsWith(".js")).text;
  browser = await chromium.launch(
    process.platform === "win32" ? { channel: "chrome" } : {},
  );
});
after(async () => browser?.close());

async function mount(t, name, handle) {
  const page = await browser.newPage();
  t.after(() => page.close());
  page.setDefaultTimeout(4000);
  await page.route("**/*", async (route) => {
    const req = route.request(),
      path = new URL(req.url()).pathname;
    if (req.isNavigationRequest())
      return route.fulfill({
        contentType: "text/html",
        body: '<!doctype html><meta charset="utf-8"><div id="app"></div>',
      });
    const response = await handle(path, req, route);
    if (response !== undefined) await route.fulfill(response);
  });
  await page.goto("http://127.0.0.1:19878/" + name);
  await page.addScriptTag({ content: script });
  return page;
}
const button = (page, name) => page.getByRole("button", { name, exact: true });

for (const channelId of ["balance", "external"])
  test("plan seats refresh after " + channelId, async (t) => {
    let sold = false,
      reads = 0;
    const page = await mount(t, "Plans", (path, req) => {
      if (path === "/api/plans") {
        reads++;
        return {
          json: {
            plans: [
              {
                id: "p",
                name: "plan",
                priceCents: 100,
                enabled: true,
                maxActiveHolders: 2,
                remainingSeats: sold ? 1 : 2,
              },
            ],
          },
        };
      }
      if (path === "/api/payment-channels")
        return { json: { channels: [{ id: "external", name: "online" }] } };
      const order = { id: "o", channelId, amountCents: 100 };
      if (path === "/api/orders") {
        assert.equal(req.postDataJSON().channelId, channelId);
        sold = channelId === "balance";
        return {
          json: { order: { ...order, state: sold ? "fulfilled" : "pending" } },
        };
      }
      if (path === "/api/orders/o") {
        sold = true;
        return { json: { ...order, state: "paid" } };
      }
      return { json: {} };
    });
    await expect(page.locator("body")).toContainText("剩余名额 2");
    await button(page, "选择权益").click();
    await page.locator("[name=channelId]").selectOption(channelId);
    await page.getByRole("checkbox").check();
    await button(page, "确认兑换").click();
    await expect.poll(() => sold).toBe(true);
    await expect(page.locator("body")).toContainText("剩余名额 1", {
      timeout: 1500,
    });
    assert.equal(reads, 2);
  });
test("settings dirty marker survives failed save and clears on success", async (t) => {
  let writes = 0;
  const page = await mount(t, "Settings", (_, req) => {
    if (req.method() === "PUT" && ++writes === 1)
      return { status: 400, json: { error: "保存被拒绝" } };
    return { json: { gostMirrors: ["https://example.org"] } };
  });
  await button(page, "中转加速站").click();
  await page.locator("textarea").fill("https://example.net");
  await expect(page.locator(".dirty-dot")).toHaveCount(1);
  await button(page, "保存加速站").click();
  await expect(page.getByText("保存被拒绝")).toBeVisible();
  await expect(page.locator(".dirty-dot")).toHaveCount(1);
  await button(page, "保存加速站").click();
  await expect(page.getByText("加速站列表已保存")).toBeVisible();
  await expect(page.locator(".dirty-dot")).toHaveCount(0, { timeout: 1500 });
});

test("legacy relay code leaves the original quota untouched", async (t) => {
  let body;
  const page = await mount(t, "AdjustCode", (_, req) => {
    body = req.postDataJSON();
    return { json: {} };
  });
  const uses = page.getByRole("spinbutton");
  await expect(uses).toHaveValue("10");
  await expect(uses).toBeDisabled({ timeout: 1000 });
  await page.getByRole("textbox", { name: "备注" }).fill("keep");
  await page.getByRole("combobox").selectOption("1");
  await button(page, "保存").click();
  await expect.poll(() => body).toEqual({ extendHours: 1, note: "keep" });
});

for (const phase of ["poll", "report", "partial", "missing", "no-count", "zero", "changed", "ok"])
  test("revoke and cleanup: " + phase, async (t) => {
    const page = await mount(t, "RevokeCode", (path, req) => {
      const failed = { status: 503, json: { error: "服务暂不可用" } };
      if (path.endsWith("/revoke")) {
        assert.equal(req.postDataJSON().deleteRelays, true);
        if (phase === "zero") return { json: { items: 0 } };
        const items = phase === "no-count" ? undefined : phase === "changed" ? 3 : 2;
        return { json: { items, task: { id: "r" } } };
      }
      if (path === "/api/tasks/r")
        return phase === "poll" ? failed : { json: { state: "succeeded" } };
      return phase === "report"
        ? failed
        : {
            json: {
              managed:
                phase === "missing"
                  ? []
                  : phase === "changed"
                  ? [{ ok: true }, { ok: true }, { ok: true }]
                  : [{ ok: true }, { ok: phase !== "partial" }],
            },
          };
    });
    await page.getByRole("radio").last().check();
    await page.getByRole("checkbox").check();
    await button(page, "作废中转码").click();
    await expect(page.locator("body")).toContainText("中转码已作废");
    const msg = {
      poll: "无法查询",
      report: "无法读取",
      partial: "1 条中转没有删除成功",
      missing: "报告不完整",
      changed: "3 条中转已删除",
      "no-count": "报告不完整",
      zero: "作废时没有需要删除的中转",
      ok: "2 条中转已删除",
    }[phase];
    await expect(page.locator("body")).toContainText(msg, { timeout: 1200 });
    await expect(page.locator("body")).not.toContainText("正在删除");
  });

test("search all segment phases and keep vanished filters explicit", async (t) => {
  let refresh = false;
  const rule = {
    id: "r1",
    routeName: "route one",
    routeId: "a",
    state: "paused",
    userEmail: "first@example.org",
    segments: [],
    retiringSegments: [{ agentName: "former" }],
    migration: { pendingSegments: [{ agentName: "future" }] },
  };
  const page = await mount(t, "AdminRules", (path) => ({
    json: path.endsWith("user-rules")
      ? {
          rules: refresh
            ? [
                {
                  ...rule,
                  routeId: "b",
                  routeName: "route two",
                  state: "active",
                  userEmail: "second@example.org",
                },
              ]
            : [rule],
        }
      : {},
  }));
  const search = page.getByLabel("搜索用户中转");
  await expect(page.getByText(rule.userEmail)).toBeVisible();
  for (const name of ["former", "future", ""]) {
    await search.fill(name);
    await expect(page.getByText(rule.userEmail)).toBeVisible({ timeout: 1300 });
  }
  const route = page.getByLabel("按线路筛选"),
    state = page.getByLabel("按规则状态筛选");
  await route.selectOption("a");
  await state.selectOption("paused");
  refresh = true;
  await page.evaluate(() =>
    document.dispatchEvent(new Event("visibilitychange")),
  );
  for (const [select, value] of [
    [route, "a"],
    [state, "paused"],
  ]) {
    await expect(select.locator("option:checked")).toContainText("0 条");
    await expect(select).toHaveValue(value);
    await select.selectOption("");
  }
  await expect(page.getByText("second@example.org")).toBeVisible();
});

test("diagnosis retry shows errors and bottom close discards delayed results", async (t) => {
  let calls = 0,
    release;
  const delayed = new Promise((done) => {
    release = done;
  });
  const page = await mount(t, "Routes", async (path, req) => {
    if (path === "/api/routes")
      return {
        json: {
          routes: [{ id: "a", name: "route one", enabled: true, online: true }],
        },
      };
    if (path === "/api/user/rules")
      return { json: { rules: [{ id: "r", routeId: "a", state: "active" }] } };
    if (path.endsWith("/diagnose")) {
      if (++calls > 1) assert.equal(new URL(req.url()).search, "?exit=1");
      if (calls === 2) return { status: 409, json: { error: "出口不可用" } };
      if (calls === 3) await delayed;
      return {
        json: { exitIndex: 1, exitCount: 2, message: "response" + calls },
      };
    }
    return { json: {} };
  });
  await button(page, "诊断").click();
  const dialog = page.getByRole("dialog");
  await button(dialog, "重新诊断").click();
  await expect(dialog).toContainText("出口不可用", { timeout: 1200 });
  await button(dialog, "重新诊断").click();
  await expect.poll(() => calls).toBe(3);
  await button(dialog, "关闭").click();
  await expect(dialog).toHaveCount(0);
  const response = page.waitForResponse((r) => r.url().includes("diagnose"));
  release();
  await (await response).finished();
  await page.evaluate(
    () =>
      new Promise((done) =>
        requestAnimationFrame(() => requestAnimationFrame(done)),
      ),
  );
  await expect(dialog).toHaveCount(0);
});
test("local import reports errors inside the modal", async (t) => {
  const page = await mount(t, "TasksPage", () => ({
    json: {
      tasks: [
        {
          id: "r",
          kind: "deploy",
          state: "succeeded",
          configHost: "example.org",
          configPort: 1234,
        },
      ],
    },
  }));
  await button(page, "导入恢复").click();
  await button(page, "保存到当前浏览器").click();
  await expect(page.getByRole("dialog")).toContainText("请选择配置文件", {
    timeout: 1300,
  });
});
test("ticket status is single-flight and retryable in the dialog", async (t) => {
  let release,
    count = 0,
    closed = false;
  const delayed = new Promise((done) => {
    release = done;
  });
  const page = await mount(t, "Tickets", async (path, req) => {
    if (req.method() === "PATCH") {
      assert.deepEqual(req.postDataJSON(), { status: "closed" });
      if (++count === 1) {
        await delayed;
        return { status: 502, json: { error: "private database exception" } };
      }
      closed = true;
    }
    return {
      json: {
        tickets: [
          {
            id: "t",
            title: "title",
            status: closed ? "closed" : "open",
            replies: [],
          },
        ],
      },
    };
  });
  await button(page, "查看 / 回复").click();
  const dialog = page.getByRole("dialog"),
    close = button(dialog, "关闭工单");
  await close.evaluate((el) => {
    el.click();
    el.click();
  });
  await expect.poll(() => count).toBe(1);
  await expect(close).toBeDisabled({ timeout: 1200 });
  release();
  await expect(dialog).toContainText("工单状态更新失败");
  await expect(dialog).not.toContainText("private");
  await close.click();
  await expect(button(dialog, "重新打开")).toBeVisible();
  assert.equal(count, 2);
});
test("downloads handle HTML, empty, internal and offline errors safely", async (t) => {
  const page = await mount(t, "Download", (path, req, route) => {
    if (path === "/network") return route.abort();
    if (path === "/internal")
      return { status: 500, json: { error: "private query" } };
    return {
      status: 502,
      body: path === "/empty" ? "" : "<html>private</html>",
    };
  });
  for (const path of ["/html", "/empty", "/internal", "/network"]) {
    const error = await page.evaluate(
      (path) => window.downloadFile(path, "file").catch((e) => e.message),
      path,
    );
    assert.match(error, /^下载失败/);
    assert.doesNotMatch(error, /private|SyntaxError|fetch/);
  }
});

test("pending UDP stays TCP-only when verification is off", async (t) => {
  const page = await mount(t, "Routes", (path) => ({
    json: path === "/api/routes"
      ? {verifyMode:"off",routes:[{id:"dest",name:"route",online:true}]}
      : {rules:[{id:"rule",routeId:"dest",state:"active",udp:"pending"}]},
  }));
  await expect(page.locator("body")).toContainText("目标校验已关闭，无法开启 UDP");
  await expect(page.locator("body")).not.toContainText("校验通过后开启");
});
