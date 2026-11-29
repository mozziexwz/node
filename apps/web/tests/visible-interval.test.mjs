import { test } from "node:test";
import assert from "node:assert/strict";
import { chromium, expect } from "@playwright/test";
import { build } from "esbuild";
import { fileURLToPath } from "node:url";

const base = "http://127.0.0.1:19881";

test("hidden tabs stop polling and refresh once when shown again", { timeout: 30000 }, async () => {
  const compiled = await build({
    stdin: {
      contents: `import React from 'react';import {createRoot} from 'react-dom/client';import {WholeSiteBackups} from './whole-site-backups';createRoot(document.getElementById('app')).render(<WholeSiteBackups/>);`,
      resolveDir: fileURLToPath(new URL("../src/", import.meta.url)),
      loader: "jsx",
    },
    bundle: true,
    write: false,
    format: "iife",
    platform: "browser",
  });
  const browser = await chromium.launch({
    headless: true,
    ...(process.platform === "win32" ? { channel: "chrome" } : {}),
  });
  try {
    const page = await browser.newPage();
    await page.clock.install();
    let reads = 0;
    const errors = [];
    page.on("pageerror", (e) => errors.push(e.message));
    await page.route("**/*", (route) => {
      const url = new URL(route.request().url());
      if (url.origin !== base) return route.abort();
      if (url.pathname === "/")
        return route.fulfill({ contentType: "text/html", body: '<div id="app"></div>' });
      if (url.pathname === "/api/admin/disaster-backups") {
        reads++;
        return route.fulfill({ json: { schedule: { enabled: false }, runs: [] } });
      }
      return route.fulfill({ json: {} });
    });
    await page.goto(base);
    await page.addScriptTag({ content: compiled.outputFiles[0].text });
    await expect.poll(() => reads).toBe(1);
    await page.clock.runFor(15000);
    await expect.poll(() => reads).toBe(2);
    const setHidden = (hidden) =>
      page.evaluate((value) => {
        Object.defineProperty(document, "hidden", { value, configurable: true });
        document.dispatchEvent(new Event("visibilitychange"));
      }, hidden);
    await setHidden(true);
    await page.clock.runFor(60000);
    await page.waitForTimeout(200);
    assert.equal(reads, 2, "hidden tab kept polling");
    await setHidden(false);
    await expect.poll(() => reads).toBe(3);
    await page.clock.runFor(15000);
    await expect.poll(() => reads).toBe(4);
    assert.deepEqual(errors, []);
  } finally {
    await browser.close();
  }
});
