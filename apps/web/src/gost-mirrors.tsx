import { useEffect, useState } from "react";
import { api, post, array, type RecordData } from "./api";
import { Badge, Button, ErrorNotice, Notice, Table, useData } from "./ui";

// Mirror prefixes are entered one per line; the server validates each one
// (https://host[:port]/ only) and an empty list means the built-in defaults.
export function parseMirrorLines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
}

export function GostMirrorSettings({ onSaved }: { onSaved?: () => void }) {
  const [text, setText] = useState(""),
    [defaults, setDefaults] = useState<string[]>([]),
    [message, setMessage] = useState(""),
    [error, setError] = useState(""),
    [loaded, setLoaded] = useState(false);
  useEffect(() => {
    let live = true;
    api("/api/admin/settings")
      .then((data) => {
        if (!live) return;
        setText((data.gostMirrors || []).join("\n"));
        setDefaults(data.gostMirrorDefaults || []);
        setLoaded(true);
      })
      .catch((e) => live && setError(e.message));
    return () => {
      live = false;
    };
  }, []);
  async function save() {
    setMessage("");
    setError("");
    try {
      const saved = await post(
        "/api/admin/settings",
        { gostMirrors: parseMirrorLines(text) },
        "PUT",
      );
      setText((saved.gostMirrors || []).join("\n"));
      setMessage("加速站列表已保存");
      onSaved?.();
    } catch (e) {
      setError((e as Error).message);
    }
  }
  return (
    <section aria-label="中转加速站">
      <h3>中转 GOST 下载加速站</h3>
      <p className="muted mt8">
        国内服务器直连 GitHub 过慢时，自备中转会依次尝试这些加速前缀；每个来源下载后都按固定 SHA-256
        校验，校验不通过立即换下一个。每行一个，形如 https://域名/，最多 10 个，按顺序尝试，最后一个按低速兜底源处理。留空使用内置默认值。
      </p>
      {loaded && (
        <label className="field full mt16">
          <span>加速前缀（每行一个）</span>
          <textarea
            rows={6}
            value={text}
            onChange={(e) => setText(e.target.value)}
            placeholder={defaults.join("\n")}
          />
        </label>
      )}
      {defaults.length > 0 && (
        <p className="muted mt8">内置默认：{defaults.join("、")}</p>
      )}
      <div className="actions mt16">
        <Button primary disabled={!loaded} onClick={() => void save()}>
          保存加速站
        </Button>
      </div>
      {message && <Notice tone="green">{message}</Notice>}
      <ErrorNotice error={error} />
    </section>
  );
}

const sourceLabel = (source: string) =>
  source === "cache"
    ? "远端缓存复用"
    : source === "direct"
      ? "GitHub 直连"
      : source === "push"
        ? "执行机 SSH 推送"
        : source.startsWith("mirror:")
          ? "加速站 " + source.slice(7)
          : source;

const failureLabels: Record<string, string> = {
  timeout: "超时",
  slow: "低速熔断",
  http: "HTTP 错误",
  sha: "校验不符",
  err: "其他错误",
};

export function gostFailureText(failures: RecordData | undefined): string {
  const parts = Object.entries(failures || {})
    .filter(([, n]) => Number(n) > 0)
    .map(([k, n]) => `${failureLabels[k] || k} ${n}`);
  return parts.length ? parts.join("，") : "—";
}

function StatsTable({
  rows,
  loading,
  error,
}: {
  rows: RecordData[];
  loading: boolean;
  error: string;
}) {
  // An empty window is not an empty resource list: say what it means.
  if (!loading && !error && rows.length === 0)
    return <p className="muted stats-empty">尚无真实中转任务的 GOST 下载记录</p>;
  return (
    <Table
      loading={loading}
      error={error}
      headers={["来源", "最终命中", "尝试", "成功率", "平均耗时", "失败原因"]}
      rows={rows.map((s) => [
        <>
          {sourceLabel(s.source)}{" "}
          {s.alert && <Badge tone="red">建议替换</Badge>}
        </>,
        String(s.hits),
        String(s.attempts),
        s.attempts ? `${Math.round(Number(s.successRate) * 100)}%` : "—",
        s.hits ? `${(Number(s.avgDurationMs) / 1000).toFixed(1)} 秒` : "—",
        gostFailureText(s.failures),
      ])}
    />
  );
}

export function GostDownloadPanel({ executors }: { executors: RecordData[] }) {
  const { data, error, loading, reload } = useData(
    "/api/admin/gost-download-stats",
  );
  const [probe, setProbe] = useState<RecordData | null>(null),
    [probing, setProbing] = useState(""),
    [probeError, setProbeError] = useState("");
  const probeable = executors.filter(
    (x) =>
      x.online &&
      Array.isArray(x.capabilities) &&
      x.capabilities.includes("gost_accelerate_v1"),
  );
  const alerts = array(data, "alerts") as unknown as string[];
  return (
    <section className="mt24" aria-label="GOST 下载统计">
      <div className="between">
        <h2>中转 GOST 下载统计</h2>
        <Button onClick={reload}>刷新统计</Button>
      </div>
      <p className="muted mt8">
        来自真实中转任务的被动统计：远端缓存复用、GitHub 直连、执行机 SSH 推送和各加速站的命中与失败原因。不含任何 IP、密码或配置。
      </p>
      {alerts.length > 0 && (
        <Notice tone="red">
          {alerts.map(sourceLabel).join("、")}
          最近 5 次真实回退连续失败或频繁返回错误内容，建议在「系统设置 → 中转加速站」替换。
        </Notice>
      )}
      <h3 className="mt16">最近 24 小时</h3>
      <div className="card flush mt8">
        <StatsTable
          rows={array(data, "last24h")}
          loading={loading}
          error={error}
        />
      </div>
      <h3 className="mt16">最近 20 次任务</h3>
      <div className="card flush mt8">
        <StatsTable
          rows={array(data, "last20")}
          loading={loading}
          error={error}
        />
      </div>
      <h3 className="mt16">加速站存活点测</h3>
      <p className="muted mt8">
        此检测仅代表所选执行机视角存活，国内实效以真实任务被动统计为准。每个加速站只请求 1 KB。
      </p>
      <div className="actions mt8">
        {probeable.length === 0 && (
          <span className="muted">没有在线且支持点测的执行机</span>
        )}
        {probeable.map((x) => (
          <Button
            key={x.id}
            disabled={!!probing}
            onClick={async () => {
              setProbing(x.id);
              setProbeError("");
              try {
                setProbe(
                  await post(`/api/admin/executors/${x.id}/probe-gost-mirrors`, {}),
                );
              } catch (e) {
                setProbeError((e as Error).message);
              } finally {
                setProbing("");
              }
            }}
          >
            {probing === x.id ? "点测中…" : `用「${x.name}」点测`}
          </Button>
        ))}
      </div>
      <ErrorNotice error={probeError} />
      {probe && (
        <div className="card flush mt8">
          <Table
            headers={["加速站", "结果", "HTTP 状态", "耗时"]}
            rows={array(probe, "results").map((p) => [
              p.mirror,
              <Badge tone={p.ok ? "green" : "red"}>
                {p.ok
                  ? "可用"
                  : ({ http: "HTTP 错误", html: "返回网页", timeout: "超时", err: "连接失败" } as Record<string, string>)[p.reason] || "不可用"}
              </Badge>,
              p.status ? String(p.status) : "—",
              `${p.ms} ms`,
            ])}
          />
        </div>
      )}
    </section>
  );
}
