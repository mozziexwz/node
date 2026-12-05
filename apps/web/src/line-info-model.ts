// A route's carrier line description: which line China Telecom, China
// Unicom and China Mobile users take to the node. Display only; the server
// keeps it as RouteLineInfo (internal/control/route_line_info.go).

export type LineMode = "" | "same" | "split" | "private";
export type CarrierKey = "telecom" | "unicom" | "mobile";
export type CarrierLines = Partial<Record<CarrierKey, string>>;
export type RouteLineInfo = {
  mode: LineMode;
  lines?: CarrierLines;
  outbound?: CarrierLines;
  return?: CarrierLines;
};
export type LineInfoDraft = {
  mode: LineMode;
  lines: Record<CarrierKey, string>;
  outbound: Record<CarrierKey, string>;
  return: Record<CarrierKey, string>;
};
/** One displayed carrier: one value, or outbound and return. */
export type LineRow = { carrier: string; values: string[] };

export const CARRIERS: [CarrierKey, string][] = [
  ["telecom", "电信"],
  ["unicom", "联通"],
  ["mobile", "移动"],
];
export const PRIVATE_LINE_TEXT = "不通公网";
export const LINE_TEXT_MAX = 40;
export const LINE_MODES: [LineMode, string][] = [
  ["", "不显示"],
  ["same", "双程线路"],
  ["split", "去程 / 回程线路"],
  ["private", "专线"],
];
export const LINE_MODE_NAME: Record<string, string> = {
  same: "双程线路",
  split: "去程 / 回程线路",
  private: "专线",
};

const blank = (): Record<CarrierKey, string> => ({
  telecom: "",
  unicom: "",
  mobile: "",
});
const fill = (lines?: CarrierLines) => ({ ...blank(), ...(lines || {}) });
const isMode = (mode: unknown): mode is LineMode =>
  mode === "same" || mode === "split" || mode === "private";

/** Editor state for a saved description (or none). */
export function lineInfoDraft(info?: RouteLineInfo | null): LineInfoDraft {
  return {
    mode: info && isMode(info.mode) ? info.mode : "",
    lines: fill(info?.lines),
    outbound: fill(info?.outbound),
    return: fill(info?.return),
  };
}

const trimmed = (lines: Record<CarrierKey, string>): CarrierLines => {
  const out: CarrierLines = {};
  for (const [key] of CARRIERS) {
    const value = (lines[key] || "").trim();
    if (value) out[key] = value;
  }
  return out;
};

/**
 * What the editor sends. Always an object, so "不显示" clears a saved
 * description; the server drops it when nothing is left to show.
 */
export function lineInfoPayload(draft: LineInfoDraft): RouteLineInfo {
  if (draft.mode === "same") return { mode: "same", lines: trimmed(draft.lines) };
  if (draft.mode === "split")
    return {
      mode: "split",
      outbound: trimmed(draft.outbound),
      return: trimmed(draft.return),
    };
  if (draft.mode === "private") return { mode: "private" };
  return { mode: "" };
}

/** Rows users see; a carrier with nothing filled in is left out. */
export function lineInfoRows(info?: RouteLineInfo | null): LineRow[] {
  if (!info || !isMode(info.mode)) return [];
  const value = (lines: CarrierLines | undefined, key: CarrierKey) =>
    (lines?.[key] || "").trim();
  if (info.mode === "private")
    return CARRIERS.map(([, carrier]) => ({
      carrier,
      values: [PRIVATE_LINE_TEXT],
    }));
  if (info.mode === "same")
    return CARRIERS.filter(([key]) => value(info.lines, key)).map(
      ([key, carrier]) => ({ carrier, values: [value(info.lines, key)] }),
    );
  return CARRIERS.filter(
    ([key]) => value(info.outbound, key) || value(info.return, key),
  ).map(([key, carrier]) => ({
    carrier,
    values: [value(info.outbound, key), value(info.return, key)],
  }));
}
