import { Fragment, useId } from "react";
import { Badge } from "./ui";
import {
  CARRIERS,
  LINE_MODE_NAME,
  LINE_TEXT_MAX,
  PRIVATE_LINE_TEXT,
  lineInfoRows,
  type CarrierKey,
  type LineInfoDraft,
  type LineMode,
  type RouteLineInfo,
} from "./line-info-model";
import "./line-info.css";

const MODE_OPTIONS: [LineMode, string][] = [
  ["", "不显示"],
  ["same", "① 双程线路"],
  ["split", "② 去程 / 回程线路"],
  ["private", "③ 专线"],
];
const HINTS: Record<LineMode, string> = {
  "": "不填写时用户端不显示线路说明。",
  same: "去程、回程走同一条线路时选择。每个运营商填一条线路；留空的运营商不显示。",
  split: "去程 = 国内 → 节点，回程 = 节点 → 国内。每个运营商分别填写；留空的不显示。",
  private: `专线固定显示三网「${PRIVATE_LINE_TEXT}」，不需要填写。`,
};
const PLACEHOLDERS: Record<CarrierKey, string> = {
  telecom: "如 CN2 GIA",
  unicom: "如 9929",
  mobile: "如 CMIN2",
};

/** Admin editor, placed under the tunnel name. */
export function LineInfoEditor({
  value,
  onChange,
}: {
  value: LineInfoDraft;
  onChange: (draft: LineInfoDraft) => void;
}) {
  const name = useId();
  const input = (
    group: "lines" | "outbound" | "return",
    key: CarrierKey,
    label: string,
  ) => (
    <input
      aria-label={label}
      value={value[group][key]}
      maxLength={LINE_TEXT_MAX}
      placeholder={PLACEHOLDERS[key]}
      onChange={(e) =>
        onChange({
          ...value,
          [group]: { ...value[group], [key]: e.target.value },
        })
      }
    />
  );
  return (
    <fieldset className="line-info-editor">
      <legend>
        线路说明<small>选填 · 显示给用户</small>
      </legend>
      <div className="line-mode" role="radiogroup" aria-label="线路说明类型">
        {MODE_OPTIONS.map(([mode, label]) => (
          <label key={mode} className={value.mode === mode ? "active" : ""}>
            <input
              type="radio"
              name={name}
              value={mode}
              checked={value.mode === mode}
              onChange={() => onChange({ ...value, mode })}
            />
            {label}
          </label>
        ))}
      </div>
      {value.mode === "same" && (
        <div className="carrier-grid one">
          <span />
          <span className="h">线路</span>
          {CARRIERS.map(([key, carrier]) => (
            <Fragment key={key}>
              <span className="c">{carrier}</span>
              {input("lines", key, `${carrier}线路`)}
            </Fragment>
          ))}
        </div>
      )}
      {value.mode === "split" && (
        <div className="carrier-grid two">
          <span />
          <span className="h">去程线路（国内 → 节点）</span>
          <span className="h">回程线路（节点 → 国内）</span>
          {CARRIERS.map(([key, carrier]) => (
            <Fragment key={key}>
              <span className="c">{carrier}</span>
              {input("outbound", key, `${carrier}去程线路`)}
              {input("return", key, `${carrier}回程线路`)}
            </Fragment>
          ))}
        </div>
      )}
      {value.mode === "private" && (
        <div className="carrier-grid one">
          <span />
          <span className="h">固定显示</span>
          {CARRIERS.map(([key, carrier]) => (
            <Fragment key={key}>
              <span className="c">{carrier}</span>
              <span className="fixed">{PRIVATE_LINE_TEXT}</span>
            </Fragment>
          ))}
        </div>
      )}
      <small className="line-hint">{HINTS[value.mode]}</small>
    </fieldset>
  );
}

/** The box on a user's route card; nothing when there is nothing to show. */
export function LineInfoView({ info }: { info?: RouteLineInfo | null }) {
  const rows = lineInfoRows(info);
  if (!info || !rows.length) return null;
  const off = info.mode === "private";
  return (
    <div className="line-info" aria-label="线路说明">
      <Badge tone="orange">{LINE_MODE_NAME[info.mode]}</Badge>
      <table>
        {info.mode === "split" && (
          <thead>
            <tr>
              <th />
              <th scope="col">去程</th>
              <th scope="col">回程</th>
            </tr>
          </thead>
        )}
        <tbody>
          {rows.map((row) => (
            <tr key={row.carrier}>
              <th scope="row">{row.carrier}</th>
              {row.values.map((text, i) => (
                <td key={i} className={off || !text ? "off" : ""}>
                  {text || "—"}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

/** The short form under a tunnel's name in the admin list. */
export function LineInfoSummary({ info }: { info?: RouteLineInfo | null }) {
  const rows = lineInfoRows(info);
  if (!info || !rows.length) return null;
  if (info.mode === "private")
    return (
      <div className="line-summary">
        <div className="row">
          <Badge tone="orange">专线</Badge>三网{PRIVATE_LINE_TEXT}
        </div>
      </div>
    );
  if (info.mode === "same")
    return (
      <div className="line-summary">
        <div className="row">
          <Badge tone="orange">双程</Badge>
          {rows.map((row) => (
            <span className="item" key={row.carrier}>
              <b>{row.carrier}</b> {row.values[0]}
            </span>
          ))}
        </div>
      </div>
    );
  return (
    <div className="line-summary">
      <div className="row">
        <Badge tone="orange">去程/回程</Badge>
      </div>
      {rows.map((row) => (
        <div className="row pair" key={row.carrier}>
          <b>{row.carrier}</b>
          <span className="vals">
            <span>去 {row.values[0] || "—"}</span>
            <span>回 {row.values[1] || "—"}</span>
          </span>
        </div>
      ))}
    </div>
  );
}
