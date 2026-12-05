import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import ts from "typescript";

const source = fs.readFileSync(
  new URL("../src/line-info-model.ts", import.meta.url),
  "utf8",
);
const output = ts.transpileModule(source, {
  compilerOptions: {
    target: ts.ScriptTarget.ES2022,
    module: ts.ModuleKind.ESNext,
  },
}).outputText;
const { lineInfoDraft, lineInfoPayload, lineInfoRows, PRIVATE_LINE_TEXT } =
  await import(
    "data:text/javascript;base64," + Buffer.from(output).toString("base64")
  );

test("a route without a line description edits as 不显示 and sends a clear", () => {
  for (const saved of [undefined, null, { mode: "bogus" }]) {
    const draft = lineInfoDraft(saved);
    assert.equal(draft.mode, "");
    assert.deepEqual(draft.lines, { telecom: "", unicom: "", mobile: "" });
    assert.deepEqual(lineInfoPayload(draft), { mode: "" });
    assert.deepEqual(lineInfoRows(saved), []);
  }
});

test("the payload trims, drops blanks and sends only the chosen mode's lines", () => {
  const draft = lineInfoDraft({
    mode: "same",
    lines: { telecom: " CN2 GIA ", unicom: "9929" },
  });
  assert.equal(draft.lines.mobile, "");
  draft.lines.mobile = "   ";
  draft.outbound.telecom = "163";
  assert.deepEqual(lineInfoPayload(draft), {
    mode: "same",
    lines: { telecom: "CN2 GIA", unicom: "9929" },
  });
  assert.deepEqual(lineInfoPayload({ ...draft, mode: "split" }), {
    mode: "split",
    outbound: { telecom: "163" },
    return: {},
  });
  assert.deepEqual(lineInfoPayload({ ...draft, mode: "private" }), {
    mode: "private",
  });
});

test("rows leave out blank carriers, keep a half-filled split row and fix 专线", () => {
  assert.deepEqual(
    lineInfoRows({ mode: "same", lines: { telecom: "CN2 GIA", unicom: " " } }),
    [{ carrier: "电信", values: ["CN2 GIA"] }],
  );
  assert.deepEqual(
    lineInfoRows({
      mode: "split",
      outbound: { telecom: "163", mobile: "CMI" },
      return: { telecom: "CN2 GIA", unicom: "9929" },
    }),
    [
      { carrier: "电信", values: ["163", "CN2 GIA"] },
      { carrier: "联通", values: ["", "9929"] },
      { carrier: "移动", values: ["CMI", ""] },
    ],
  );
  assert.deepEqual(lineInfoRows({ mode: "same", lines: {} }), []);
  assert.deepEqual(
    lineInfoRows({ mode: "private", lines: { telecom: "ignored" } }),
    ["电信", "联通", "移动"].map((carrier) => ({
      carrier,
      values: [PRIVATE_LINE_TEXT],
    })),
  );
  assert.equal(PRIVATE_LINE_TEXT, "不通公网");
});
