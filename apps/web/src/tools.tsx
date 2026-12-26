import { useEffect, useState } from "react";
import {
  ArrowRight,
  ShieldCheck,
  Upload,
  Download,
  KeyRound,
  LockKeyhole,
  CircleCheck,
  MonitorDown,
  Server,
  CircleArrowUp,
  FileDown,
} from "lucide-react";
import { sha256 } from "@noble/hashes/sha2.js";
import { api, post, requestID, download, RecordData, array } from "./api";
import { saveLocal, getLocal, deleteLocal } from "./vault";
import {
  Field,
  Select,
  Check,
  Button,
  Notice,
  Header,
  Modal,
  Table,
  Badge,
  date,
  useData,
  ErrorNotice,
  Empty,
} from "./ui";
import { SelfTest } from "./relay-verify";
import { LocalHint } from "./local-app";
import { NodeUpgradeNotes } from "./node-upgrade";
export type SSH = {
  host: string;
  port: number;
  user: string;
  authMethod?: "password" | "key";
  password: string;
  privateKey?: string;
  passphrase?: string;
  fingerprint: string;
  trustMode?: "tofu" | "strict";
  replaceFingerprint?: string;
  _rememberedFingerprint?: string;
};
export const newSSH = (): SSH => ({
  host: "",
  port: 22,
  user: "root",
  authMethod: "password",
  password: "",
  privateKey: "",
  passphrase: "",
  fingerprint: "",
  trustMode: "tofu",
});
// Clears every secret after a submission; nothing is kept for the next task.
export const withoutSecrets = (value: SSH): SSH => ({
  ...value,
  password: "",
  privateKey: "",
  passphrase: "",
});
// Only the chosen login method's secret is sent.
function sshPayload(value: SSH): SSH {
  const { _rememberedFingerprint: _unused, ...input } = value;
  return input.authMethod === "key"
    ? { ...input, password: "" }
    : { ...input, authMethod: "password", privateKey: "", passphrase: "" };
}
const keyLimit = 16 * 1024;
export type KeyInfo = { label: string; fingerprint?: string; error?: string };
// Reads only the public part of an OpenSSH private key to show what was
// pasted. The key itself is validated again by the server before any use.
export function describePrivateKey(text: string): KeyInfo | null {
  const trimmed = text.trim();
  if (!trimmed) return null;
  if (trimmed.startsWith("PuTTY-User-Key-File-"))
    return {
      label: "",
      error: "PuTTY 的 .ppk 请先用 PuTTYgen 导出为 OpenSSH 格式。",
    };
  if (new TextEncoder().encode(text).length > keyLimit)
    return { label: "", error: "私钥不能超过 16 KB。" };
  const match = trimmed.match(
    /^-----BEGIN ([A-Z0-9 ]+)-----\s+([\s\S]*?)\s*-----END \1-----$/,
  );
  if (!match)
    return {
      label: "",
      error: "无法识别私钥，请粘贴完整的 OpenSSH 私钥（含 BEGIN 和 END 行）。",
    };
  const kind = match[1];
  if (kind === "RSA PRIVATE KEY") return { label: "RSA 私钥（PEM）" };
  if (kind === "EC PRIVATE KEY") return { label: "ECDSA 私钥（PEM）" };
  if (kind === "PRIVATE KEY" || kind === "ENCRYPTED PRIVATE KEY")
    return { label: "PKCS#8 私钥" };
  if (kind !== "OPENSSH PRIVATE KEY")
    return { label: "", error: "仅支持 ed25519、ECDSA、RSA 私钥。" };
  try {
    const raw = Uint8Array.from(atob(match[2].replace(/\s+/g, "")), (c) =>
      c.charCodeAt(0),
    );
    const magic = "openssh-key-v1\0";
    if (new TextDecoder().decode(raw.slice(0, magic.length)) !== magic)
      throw new Error();
    let offset = magic.length;
    const view = new DataView(raw.buffer);
    const next = () => {
      const size = view.getUint32(offset);
      const value = raw.slice(offset + 4, offset + 4 + size);
      if (value.length !== size) throw new Error();
      offset += 4 + size;
      return value;
    };
    const cipher = new TextDecoder().decode(next());
    next();
    next();
    offset += 4;
    const blob = next();
    const type = new TextDecoder().decode(
      blob.slice(4, 4 + new DataView(blob.buffer).getUint32(0)),
    );
    const name =
      type === "ssh-ed25519"
        ? "ED25519"
        : type === "ssh-rsa"
          ? "RSA"
          : type.startsWith("ecdsa-sha2-")
            ? "ECDSA"
            : "";
    if (!name) return { label: "", error: "仅支持 ed25519、ECDSA、RSA 私钥。" };
    const digest = btoa(String.fromCharCode(...sha256(blob))).replace(
      /=+$/,
      "",
    );
    return {
      label:
        name + " 私钥" + (cipher === "none" ? "" : "（已加密，请填写口令）"),
      fingerprint: "SHA256:" + digest.slice(0, 4) + "…" + digest.slice(-4),
    };
  } catch {
    return { label: "", error: "私钥内容不完整，请重新复制或从文件读取。" };
  }
}
export async function prepareSSH(
  value: SSH,
  onChange?: (s: SSH) => void,
): Promise<SSH> {
  const input = sshPayload(value);
  if (input.authMethod === "key") {
    const info = describePrivateKey(input.privateKey || "");
    if (!info) throw new Error("请粘贴 SSH 私钥，或从文件读取。");
    if (info.error) throw new Error(info.error);
  }
  if (value.trustMode === "strict") {
    if (!value.fingerprint)
      throw new Error("请展开高级设置，核对这台服务器的身份后再继续。");
    return input;
  }
  const probe = await post("/api/fingerprints", {
    host: value.host,
    port: value.port,
  });
  const previous = String(probe.rememberedFingerprint || "");
  if (
    previous &&
    previous !== probe.fingerprint &&
    (value.replaceFingerprint !== previous ||
      value.fingerprint !== probe.fingerprint)
  ) {
    onChange?.({
      ...value,
      fingerprint: probe.fingerprint,
      replaceFingerprint: "",
      _rememberedFingerprint: previous,
    });
    throw new Error("服务器身份已变化，请在高级设置中核对。");
  }
  return {
    ...input,
    trustMode: "tofu",
    fingerprint: probe.fingerprint,
    replaceFingerprint:
      previous !== probe.fingerprint ? value.replaceFingerprint : "",
  };
}
// Kinds whose configuration is the node's own (direct) one.
const nodeKinds = ["deploy", "upgrade", "fetch-config"];
function configName(task: RecordData) {
  const base = String(
    task.remark || (nodeKinds.includes(task.kind) ? "直连" : "自备中转"),
  )
    .replace(/[<>:"/\\|?*\u0000-\u001f\u007f]/g, "_")
    .replace(/[. ]+$/g, "")
    .slice(0, 60);
  return (
    (base && !/^(con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)/i.test(base)
      ? base
      : "MSBOOST配置") + ".json"
  );
}
export function SSHFields({
  value,
  onChange,
  title,
  showHelp = true,
  label = "SSH 登录方式",
  passwordHint = "仅用于本次任务，不进入任务记录。",
  keyHint = "仅用于本次任务，不进入任务记录，也不保存到浏览器。",
  keyNote = "",
  keyHelp = false,
  trustNote = "",
}: {
  value: SSH;
  onChange: (s: SSH) => void;
  title: string;
  showHelp?: boolean;
  label?: string;
  passwordHint?: string;
  keyHint?: string;
  keyNote?: string;
  keyHelp?: boolean;
  trustNote?: string;
}) {
  const [checking, setChecking] = useState(false),
    [observed, setObserved] = useState(""),
    [error, setError] = useState(""),
    [fileError, setFileError] = useState("");
  const usesKey = value.authMethod === "key";
  const keyInfo = usesKey ? describePrivateKey(value.privateKey || "") : null;
  function change(k: keyof SSH, v: string | number) {
    onChange({
      ...value,
      [k]: v,
      ...(["host", "port"].includes(k)
        ? {
            fingerprint: "",
            replaceFingerprint: "",
            _rememberedFingerprint: "",
          }
        : {}),
    });
    if (["host", "port"].includes(k)) setObserved("");
  }
  return (
    <>
      <div className="form-grid">
        <Field
          label={title}
          value={value.host}
          onChange={(e) => change("host", e.target.value)}
          placeholder="填写公网 IP 地址"
          disabled={checking}
          required
        />
        <Field
          label="SSH 端口"
          type="number"
          min={1}
          max={65535}
          // An emptied field stays empty while typing instead of showing 0;
          // the required check stops an empty port from being sent.
          value={value.port || ""}
          disabled={checking}
          onChange={(e) => change("port", Number(e.target.value))}
          required
        />
        <Field
          label="SSH 用户名"
          value={value.user}
          onChange={(e) => change("user", e.target.value)}
          required
        />
        <div className="field">
          <span>登录方式</span>
          <div className="segmented full" role="tablist" aria-label={label}>
            {(
              [
                ["password", "密码", LockKeyhole],
                ["key", "密钥", KeyRound],
              ] as const
            ).map(([method, name, Icon]) => (
              <button
                type="button"
                role="tab"
                key={method}
                aria-selected={(value.authMethod || "password") === method}
                className={
                  (value.authMethod || "password") === method ? "active" : ""
                }
                onClick={() => {
                  setFileError("");
                  // Switching drops the other method's secret at once.
                  onChange({
                    ...value,
                    authMethod: method,
                    password: "",
                    privateKey: "",
                    passphrase: "",
                  });
                }}
              >
                <Icon size={14} />
                {name}
              </button>
            ))}
          </div>
        </div>
        {!usesKey ? (
          <label className="field span-all">
            <span>SSH 密码</span>
            <input
              value={value.password}
              onChange={(e) => change("password", e.target.value)}
              type="password"
              autoComplete="off"
              required
            />
            {passwordHint && <small>{passwordHint}</small>}
          </label>
        ) : (
          <>
            <label className="field span-all">
              <span>SSH 私钥</span>
              <textarea
                className="key-input"
                rows={5}
                wrap="off"
                spellCheck={false}
                autoComplete="off"
                placeholder={
                  "-----BEGIN OPENSSH PRIVATE KEY-----\n粘贴私钥全文，或从文件读取\n-----END OPENSSH PRIVATE KEY-----"
                }
                value={value.privateKey || ""}
                onChange={(e) => change("privateKey", e.target.value)}
                required
              />
              {keyHint && <small>{keyHint}</small>}
            </label>
            <div className="key-tools span-all">
              <label className="btn small file-btn">
                <Upload size={14} />
                从文件读取
                <input
                  type="file"
                  className="sr-only"
                  aria-label="从文件读取私钥"
                  onChange={async (e) => {
                    const file = e.target.files?.[0];
                    e.target.value = "";
                    setFileError("");
                    if (!file) return;
                    if (file.size > keyLimit) {
                      setFileError("私钥文件不能超过 16 KB。");
                      return;
                    }
                    change("privateKey", await file.text());
                  }}
                />
              </label>
              {keyInfo?.label && (
                <span className="key-ok">
                  <CircleCheck size={14} />
                  已识别 {keyInfo.label}
                  {keyInfo.fingerprint && ` · 公钥指纹 ${keyInfo.fingerprint}`}
                </span>
              )}
              {!keyInfo?.label && keyNote && (
                <span className="muted">{keyNote}</span>
              )}
            </div>
            {(keyInfo?.error || fileError) && (
              <div className="span-all">
                <ErrorNotice error={keyInfo?.error || fileError} />
              </div>
            )}
            <label className="field">
              <span>私钥口令（可选）</span>
              <input
                type="password"
                autoComplete="off"
                placeholder="私钥没有口令时留空"
                value={value.passphrase || ""}
                onChange={(e) => change("passphrase", e.target.value)}
              />
            </label>
            {keyHelp && (
              <details className="span-all key-help">
                <summary>建议：为中转码单独生成一把密钥</summary>
                <p className="muted mt8">
                  中转码失效后，在服务器上删掉这把公钥即可彻底收回权限，不影响你自己的登录。在自己电脑上运行：
                </p>
                <div className="code-panel">
                  {`ssh-keygen -t ed25519 -f msboost-relay -C msboost-relay -N ""\nssh-copy-id -i msboost-relay.pub root@${value.host || "服务器IP"}`}
                </div>
                <p className="muted mt8">
                  然后把 msboost-relay（私钥）填到上面。中转码失效后，删除服务器
                  ~/.ssh/authorized_keys 里注释为 msboost-relay 的那一行。
                </p>
              </details>
            )}
          </>
        )}
      </div>
      {showHelp && (
        <Notice>
          填写服务器信息即可，提交时会自动核对服务器身份。首次连接会记住这台服务器，以后身份变化会暂停操作。密码或密钥会在连接时验证。
        </Notice>
      )}
      <details
        className="mt8"
        open={
          !!value._rememberedFingerprint &&
          value._rememberedFingerprint !== value.fingerprint
        }
      >
        <summary>高级设置：核对服务器身份</summary>
        <p className="muted mt8">
          {trustNote ||
            "“指纹”是服务器的身份标记，不是密码。首次自动记住的身份还未经过服务商确认；需要更严格的检查时，可与服务商控制台提供的指纹核对。重装后指纹可能变化，没有重装却发生变化时请停止操作。"}
        </p>
        <Select
          label="验证方式"
          value={value.trustMode || "tofu"}
          onChange={(e) =>
            onChange({
              ...value,
              trustMode: e.target.value as "tofu" | "strict",
              fingerprint: "",
              replaceFingerprint: "",
            })
          }
        >
          <option value="tofu">自动记住服务器，之后自动核对</option>
          <option value="strict">与服务商控制台的指纹手动核对</option>
        </Select>
        <Button
          disabled={checking || !value.host}
          onClick={async () => {
            setChecking(true);
            setError("");
            try {
              const result = await post("/api/fingerprints", {
                host: value.host,
                port: value.port,
              });
              setObserved(result.fingerprint);
              onChange({
                ...value,
                fingerprint: "",
                _rememberedFingerprint: result.rememberedFingerprint || "",
                replaceFingerprint: "",
              });
            } catch (e) {
              setError((e as Error).message);
            } finally {
              setChecking(false);
            }
          }}
        >
          <ShieldCheck size={16} />
          {checking ? "正在检查…" : "验证指纹"}
        </Button>
        <p className="muted mt8">
          这里仅检查服务器身份；密码是否正确，要等实际连接时才能确认。
        </p>
        {observed && (
          <div className="mt16">
            <div className="code-panel">{observed}</div>
            <Check
              checked={value.fingerprint === observed}
              onChange={(e) =>
                onChange({
                  ...value,
                  fingerprint: e.target.checked ? observed : "",
                })
              }
              label="我已与服务商控制台提供的指纹核对一致"
            />
          </div>
        )}
        {value._rememberedFingerprint &&
          value._rememberedFingerprint !== (value.fingerprint || observed) && (
            <div className="mt16">
              <Notice tone="red">
                服务器身份已变化。若没有重装或更换服务器，请停止操作。
              </Notice>
              <p className="muted mt8">
                这台服务器的身份与上次不同，操作已暂停。若刚重装过服务器，请到服务商控制台核对，再在高级设置中确认；没有重装过请先联系服务商。
              </p>
              <p className="mono">原指纹：{value._rememberedFingerprint}</p>
              <p className="mono">新指纹：{value.fingerprint || observed}</p>
              <Check
                checked={
                  value.replaceFingerprint === value._rememberedFingerprint
                }
                onChange={(e) =>
                  onChange({
                    ...value,
                    fingerprint: value.fingerprint || observed,
                    replaceFingerprint: e.target.checked
                      ? value._rememberedFingerprint
                      : "",
                  })
                }
                label="我已在服务商控制台核对新指纹，确认是自己的服务器，允许更新记录"
              />
            </div>
          )}
        <ErrorNotice error={error} />
      </details>
    </>
  );
}
export function ConfigUpload({
  onLoad,
  loaded,
}: {
  onLoad: (d: RecordData | null) => void;
  // Whether the parent still holds the loaded configuration.
  loaded?: boolean;
}) {
  const [error, setError] = useState(""),
    [name, setName] = useState("");
  // A submit clears the parent's configuration; the field then forgets the
  // file name too, instead of showing a file that is no longer used.
  useEffect(() => {
    if (loaded === false) setName("");
  }, [loaded]);
  return (
    <div className="upload-zone">
      <Upload size={24} className="orange" />
      <h4 className="mt8">上传 MSBOOST 配置 JSON</h4>
      <input
        type="file"
        accept=".json,application/json"
        aria-label="上传节点配置 JSON"
        onChange={async (e) => {
          onLoad(null);
          const f = e.target.files?.[0];
          // Choosing the same file again after a submit must load it again.
          e.target.value = "";
          setError("");
          setName("");
          if (!f) return;
          try {
            if (f.size > 128 * 1024) throw new Error("配置文件不能大于 128 KB");
            const d = JSON.parse(await f.text());
            if (
              !Array.isArray(d.profiles) ||
              d.profiles.length !== 1 ||
              d.profiles[0]?.servers?.length !== 1 ||
              !nodeBindings(d.profiles[0]?.servers[0]?.portBindings)
            )
              throw new Error(
                "请选择仅含一个 profile、一个服务器和一个端口的配置",
              );
            if (!d.profiles[0].user?.name || !d.profiles[0].user?.password)
              throw new Error("配置缺少节点认证");
            onLoad(d);
            setName(f.name);
          } catch (e) {
            setError((e as Error).message);
          }
        }}
      />
      <small>{name || "只用于当前任务；免费工具配置保存在当前浏览器。"}</small>
      <ErrorNotice error={error} />
    </div>
  );
}
const states: Record<string, string> = {
  queued: "等待执行机",
  running: "执行中",
  succeeded: "已完成",
  failed: "失败",
  unknown: "提交结果不明确",
  interrupted: "已中断",
  executed: "已执行 DD 操作",
};
export const taskKinds: Record<string, string> = {
  deploy: "部署 MSBOOST",
  upgrade: "升级节点",
  "fetch-config": "取回配置文件",
  relay: "自备中转",
  dd: "DD 系统",
  fingerprint: "验证指纹",
  front: "前置机",
  "cleanup-preview": "卸载检查",
  cleanup: "卸载组件",
  "relay-check": "生成中转码检查",
  "relay-code": "使用中转码",
  "relay-inventory": "读取中转列表",
  "relay-manage": "管理中转",
  "relay-verify": "中转校验",
  "gost-mirror-probe": "加速站点测试",
};
// Kinds whose result never contains a client configuration.
const noConfigKinds = [
  "dd",
  "fingerprint",
  "front",
  "cleanup",
  "cleanup-preview",
  "relay-check",
  "relay-inventory",
  "relay-manage",
  "relay-verify",
  "gost-mirror-probe",
];
const phases: Record<string, string> = {
  queued: "等待执行机",
  executing: "执行中",
  complete: "完成",
  fingerprint: "验证指纹",
  validate: "参数校验",
  install: "安装",
  config: "配置交付",
  prepare: "重装准备（未提交重启）",
  submitted: "重装重启已提交",
  submission_unknown: "重启提交待核实",
  preflight: "运行环境检查",
  target: "目标连接检查",
  relay: "中转部署",
  front: "前置机部署",
  integrity: "完整性校验",
  extract: "资源解压",
  binary: "程序架构 / 启动验证",
  dependencies: "系统依赖",
  download: "资源下载",
  service: "服务启动",
  self_test: "本地自测",
  execution: "远端执行",
  ssh_connect: "SSH 网络连接",
  ssh_host_key: "SSH 主机校验",
  ssh_auth: "SSH 认证",
  ssh_handshake: "SSH 握手",
  ssh_session: "SSH 会话",
  executor: "执行机通信",
  executor_timeout: "执行机通信超时",
  server_restart: "服务重启中断",
  waiting_result: "等待执行结果回传",
  manually_reconciled: "已核实操作结束",
  executor_revoked: "执行机已撤销，需核实 VPS",
  ownership: "受管所有权检查",
  cleanup: "清理",
  verify: "目标校验",
  node_check: "节点检查",
  bbr: "BBR 网络参数",
  reboot: "提交重启",
  queue_timeout: "排队超时（未开始执行）",
};
// While a task runs, a progress phase reads as the step in progress; once it
// ends, the same name shows the result label above.
const runningPhases: Record<string, string> = {
  ssh_connect: "正在连接 SSH",
  preflight: "正在检查运行环境",
  install: "正在安装",
  self_test: "正在本地自测",
  prepare: "正在准备重装（未提交重启）",
  reboot: "正在提交重启",
  verify: "正在校验目标",
};
export function taskPhaseLabel(task: RecordData): string {
  if (task.state === "running" && runningPhases[task.phase])
    return runningPhases[task.phase];
  return phases[task.phase] || "等待结果";
}
// Queue time counts from creation, run time from the claim.
export function taskTiming(task: RecordData, now = Date.now()): string {
  if (task.state === "queued" && task.createdAt) {
    const seconds = Math.max(0, Math.floor((now - task.createdAt) / 1000));
    return `已排队 ${seconds} 秒`;
  }
  if (task.state === "running" && task.claimedAt) {
    const seconds = Math.max(0, Math.floor((now - task.claimedAt) / 1000));
    return `已执行 ${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`;
  }
  return "";
}
// queuePosition and executorsBusy are read-only facts of a queued task.
export function taskQueueNotice(task: RecordData): string {
  if (task.state !== "queued" || typeof task.queuePosition !== "number")
    return "";
  if (task.queuePosition > 0)
    return `执行机正在处理其他任务，前面还有 ${task.queuePosition} 个任务`;
  return task.executorsBusy ? "执行机正在处理其他任务，即将为你领取" : "";
}
// A node's configuration has one TCP binding and, when the node serves UDP, a
// UDP binding on the same port right after it.
function nodeBindings(bindings: unknown) {
  if (!Array.isArray(bindings) || bindings.length < 1 || bindings.length > 2)
    return false;
  const [tcp, udp] = bindings;
  return (
    String(tcp?.protocol).toUpperCase() === "TCP" &&
    (udp === undefined ||
      (String(udp?.protocol).toUpperCase() === "UDP" &&
        Number(udp?.port) === Number(tcp?.port)))
  );
}
function configHasUDP(d: RecordData | null) {
  const bindings = d?.profiles?.[0]?.servers?.[0]?.portBindings;
  return nodeBindings(bindings) && bindings.length === 2;
}
const healthLabels: Record<string, string> = {
  bbr: "BBR 网络优化",
  fail2ban: "SSH 防护",
  service: "服务运行",
  localSelfTest: "本地自测",
  publicTCP: "公网 TCP 可达性",
  publicUDP: "公网 UDP 可达性",
};
const healthValues: Record<string, string> = {
  enabled: "已启用",
  unavailable: "未启用（不影响基础服务）",
  partial: "部分服务器未启用",
  review_required: "优化失败，部分参数需核查",
  running: "运行中",
  stopped: "未运行",
  passed: "通过",
  reachable: "可达",
  unreachable: "不可达",
  not_tested: "未检测",
  off: "未开启",
  target_tcp_reachable: "目标 TCP 可达",
  unknown: "未知",
};
// SSH protection (fail2ban) has states of its own.
const fail2banValues: Record<string, string> = {
  enabled: "已启用",
  existing: "已有 fail2ban 配置，未改动",
  unavailable: "未启用（不影响基础服务）",
  review_required: "配置失败，请检查 fail2ban 服务",
};
export function TaskDetail({
  task,
  onClose,
  owner,
  save = false,
}: {
  task: RecordData;
  onClose: () => void;
  owner: string;
  save?: boolean;
}) {
  const [current, setCurrent] = useState(task),
    [config, setConfig] = useState<unknown>(null),
    [status, setStatus] = useState(""),
    [error, setError] = useState(""),
    [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!["queued", "running"].includes(current.state)) return;
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [current.state]);
  useEffect(() => {
    // A finished task is not polled at all. One awaiting review changes only
    // when someone confirms it, so it is checked less often.
    const active = ["queued", "running"].includes(current.state);
    if (!active && !current.needsReview) return;
    let live = true;
    const timer = setInterval(
      () => {
        api("/api/tasks/" + task.id)
          .then((r) => {
            if (!live) return;
            setCurrent(r.task || r);
            setError(""); // a passing hiccup is not left on screen
          })
          .catch((e) => {
            if (live) setError(e.message);
          });
      },
      active ? 2000 : 15000,
    );
    return () => {
      live = false;
      clearInterval(timer);
    };
  }, [task.id, current.state, current.needsReview]);
  useEffect(() => {
    if (
      !current.configAvailable ||
      current.kind === "dd" ||
      current.userId !== owner
    )
      return;
    let live = true;
    api("/api/tasks/" + current.id + "/config")
      .then(async (d) => {
        if (!live) return;
        setConfig(d);
        if (!save) {
          setStatus("仅本次可下载");
          return;
        }
        try {
          await saveLocal(owner, current.id, d, configName(current));
          if (live) setStatus("已存当前浏览器");
        } catch {
          if (live) setStatus("仅本次可下载：浏览器存储不可用，请立即下载。");
        }
      })
      .catch((e) => {
        if (live) setError(e.message);
      });
    return () => {
      live = false;
    };
  }, [current.configAvailable, current.id, current.kind, owner, save]);
  return (
    <Modal title="任务详情" onClose={onClose}>
      <div className="between">
        <Badge
          tone={
            ["failed", "unknown", "interrupted"].includes(current.state)
              ? "red"
              : "orange"
          }
        >
          {states[current.state] || current.state}
        </Badge>
        <small>{date(current.createdAt)}</small>
      </div>
      <div className="kv">
        <span>任务编号</span>
        <strong className="mono">{current.id}</strong>
      </div>
      <div className="kv">
        <span>服务器</span>
        <strong>{current.host}</strong>
      </div>
      <p className="mt16">
        {current.message || phases[current.phase] || "等待执行机接收任务"}
      </p>
      {taskQueueNotice(current) && (
        <Notice tone="orange">{taskQueueNotice(current)}</Notice>
      )}
      <div className="kv">
        <span>执行阶段</span>
        <strong>{taskPhaseLabel(current)}</strong>
      </div>
      {taskTiming(current, now) && (
        <div className="kv">
          <span>{current.state === "queued" ? "排队时间" : "执行时间"}</span>
          <strong>{taskTiming(current, now)}</strong>
        </div>
      )}
      {current.errorCode && <small>诊断编号：{current.errorCode}</small>}
      {current.nextStep && (
        <Notice tone="orange">下一步：{current.nextStep}</Notice>
      )}
      {current.health && (
        <Table
          headers={["检查项目", "结果"]}
          rows={Object.entries(healthLabels)
            // Results from before nodes served UDP have no UDP row.
            .filter(([k]) => k !== "publicUDP" || !!current.health.publicUDP)
            // Only a deploy or upgrade run by a current executor reports it.
            .filter(([k]) => k !== "fail2ban" || !!current.health.fail2ban)
            // Fetching a configuration runs no self-test and leaves BBR alone.
            .filter(
              ([k]) =>
                current.kind !== "fetch-config" ||
                k === "service" ||
                k === "publicTCP" ||
                k === "publicUDP",
            )
            .map(([k, label]) => [
              label,
              (k === "fail2ban" ? fail2banValues : healthValues)[
                current.health[k]
              ] || "未知",
            ])}
        />
      )}
      {current.health && !current.verify && (
        <p className="muted mt8">
          游戏实际连接需由客户端自行验证；端口可达不代表游戏可正常使用。
        </p>
      )}
      {current.verify && <SelfTest verify={current.verify} />}
      {current.cleanup && (
        <Table
          headers={["清理对象", "类型"]}
          rows={(current.cleanup.items || []).map((item: RecordData) => [
            item.path,
            item.kind === "firewall"
              ? "本项目创建的防火墙规则"
              : item.kind === "directory"
                ? "目录"
                : "文件",
          ])}
        />
      )}
      <div className="mt16">
        {current.kind === "dd" && current.state === "executed" ? (
          <Notice tone="orange">
            已执行 DD 操作，请等待15分钟以上，再执行部署
            MSBOOST。此状态仅表示操作已提交，不表示系统安装完成。
          </Notice>
        ) : current.kind === "dd" && current.state === "unknown" ? (
          <Notice tone="red">
            重装提交结果不明确。请先使用 VPS 控制台检查状态，不要直接重复提交。
          </Notice>
        ) : null}
      </div>
      {Array.isArray(current.hops) && current.hops.length > 0 && (
        <Table
          headers={["中转顺序", "连接路径"]}
          rows={[...current.hops]
            .reverse()
            .map((hop: RecordData, index) => [
              `第 ${index + 1} 段`,
              `${hop.fromHost}:${hop.fromPort} → ${hop.toHost}:${hop.toPort}`,
            ])}
        />
      )}
      {config != null && (
        <div className="mt24">
          <Notice tone="orange">
            {status || "配置已就绪"}
            。配置已保存在当前浏览器时，请下载备份。清除网站数据或更换设备后，本机配置可能无法恢复。
            {configHasUDP(config) &&
              "这份配置同时支持 TCP 和 UDP，在启动器里选 UDP 需要 v1.2.0 或更新版本的 MSBOOST 启动器。"}
          </Notice>
          <div className="result-actions">
            <Button
              primary
              onClick={() => download(config, configName(current))}
            >
              <Download size={16} />
              下载配置
            </Button>
            <Button
              className="soft"
              onClick={() => {
                onClose();
                location.hash = "launcher";
                scrollTo(0, 0);
              }}
            >
              <MonitorDown size={16} />
              获取 MSBOOST 启动器
              <ArrowRight size={15} />
            </Button>
          </div>
        </div>
      )}
      {current.needsReview && (
        <div className="mt24">
          <Notice tone="orange">
            此服务器仍被原任务占用。请从 VPS
            控制台确认部署、清理或重装已结束；解除占用不会停止远程命令，也不代表原任务成功。
          </Notice>
          <Button
            className="mt16"
            onClick={async () => {
              if (
                !confirm(
                  "已在 VPS 控制台核实原操作结束，且没有仍在运行的安装、清理或重装程序？仅确认后才能继续新操作。",
                )
              )
                return;
              try {
                await post(`/api/tasks/${current.id}/reconcile`, {
                  confirm: "CONFIRM_TASK_ENDED",
                });
                setCurrent(await api(`/api/tasks/${current.id}`));
              } catch (e) {
                setError((e as Error).message);
              }
            }}
          >
            已核实结束，解除占用
          </Button>
        </div>
      )}
      {current.kind === "front" &&
        !["queued", "running"].includes(current.state) && (
          <CleanupPanel
            scope="relay"
            user={{ id: owner }}
            managedTaskId={`${current.id}p`}
            initialHost={current.host}
          />
        )}
      <ErrorNotice error={error} />
    </Modal>
  );
}
export function EmailGate({ onNavigate }: { onNavigate: (p: string) => void }) {
  return (
    <div className="card email-gate41">
      <ShieldCheck size={30} className="orange" />
      <h2>请先验证注册邮箱</h2>
      <p>请先验证注册邮箱，再使用部署 MSBOOST、自备中转和 DD 系统。</p>
      <div className="actions">
        <Button primary onClick={() => onNavigate("account")}>
          前往验证邮箱
        </Button>
        <Button onClick={() => onNavigate("tasks")}>查看历史任务</Button>
      </div>
    </div>
  );
}
export function needsEmailGate(user: RecordData, settings: RecordData) {
  return (
    user.role !== "admin" &&
    settings.freeToolsRequireVerifiedEmail &&
    !user.emailVerifiedAt
  );
}
export function QuotaBar({
  q,
  note,
  aside,
}: {
  q?: RecordData;
  note?: string;
  aside?: React.ReactNode;
}) {
  if (!q) return null;
  return (
    <div className="quota">
      <span>
        操作限额 每 <b>{q.minutes} 分钟</b>最多 <b>{q.count} 次</b> · 剩余{" "}
        <b>{q.remaining} 次</b>
      </span>
      <small>
        {aside ??
          `${note || (q.remaining ? "当前可操作" : `下次可用：${date(q.nextAt)}`)} · 失败操作也计次`}
      </small>
    </div>
  );
}
export const MAX_RELAY_RATE_MBPS = 50;

export function rateRange(settings: RecordData) {
  const codes = settings.relayCodes || {};
  const min = Number(codes.rateMinMbps) || 1,
    max = Math.min(Number(codes.rateMaxMbps) || MAX_RELAY_RATE_MBPS, MAX_RELAY_RATE_MBPS);
  const fallback = Number(codes.defaultRateMbps) || 5;
  return {
    min,
    max,
    fallback: Math.min(max, Math.max(min, fallback)),
  };
}
export function RateSelect({
  label,
  value,
  onChange,
  settings,
  hint,
}: {
  label: string;
  value: number;
  onChange: (n: number) => void;
  settings: RecordData;
  hint?: string;
}) {
  const range = rateRange(settings);
  const options = [];
  for (let n = range.min; n <= range.max; n++) options.push(n);
  return (
    <label className="field">
      <span>{label}</span>
      <select value={value} onChange={(e) => onChange(Number(e.target.value))}>
        {options.map((n) => (
          <option key={n} value={n}>
            {n} Mbps{n === range.fallback ? "（默认）" : ""}
          </option>
        ))}
      </select>
      {hint && <small>{hint}</small>}
    </label>
  );
}
// The working form of one free tool. The relay page embeds it as its
// manual mode; deploy and DD use it inside ToolPage.
export function ToolForm({
  kind,
  user,
  settings,
  sshValue,
  onSSHChange,
  frontValue,
  onFrontChange,
}: {
  kind: string;
  user: RecordData;
  settings: RecordData;
  sshValue?: SSH;
  onSSHChange?: (s: SSH) => void;
  frontValue?: SSH;
  onFrontChange?: (s: SSH) => void;
}) {
  const [localSSH, setLocalSSH] = useState(newSSH),
    [localFront, setLocalFront] = useState(newSSH);
  const ssh = sshValue ?? localSSH,
    setSSH = onSSHChange ?? setLocalSSH,
    front = frontValue ?? localFront,
    setFront = onFrontChange ?? setLocalFront;
  const [useFront, setUseFront] = useState(false),
    [portMode, setPortMode] = useState("keep"),
    [passwordMode, setPasswordMode] = useState("keep"),
    [loginMode, setLoginMode] = useState<"key" | "password">("key"),
    [newPort, setNewPort] = useState(""),
    [newPassword, setNewPassword] = useState(""),
    [config, setConfig] = useState<RecordData | null>(null),
    [remark, setRemark] = useState(""),
    [rate, setRate] = useState(() => rateRange(settings).fallback),
    [erase, setErase] = useState(false),
    [busy, setBusy] = useState(false),
    [error, setError] = useState(""),
    [task, setTask] = useState<RecordData | null>(null);
  const { data: quotas, reload } = useData("/api/tasks");
  // Upgrading a node and fetching its configuration are deploy-page modes:
  // they share its quota, and the SSH filled in carries over between modes.
  const node = kind === "upgrade" || kind === "fetch-config";
  const q = quotas?.limits?.[node ? "deploy" : kind];
  const keyLogin = ssh.authMethod === "key";
  useEffect(() => setError(""), [kind]);
  async function submit(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    setError("");
    if (kind === "relay" && !config) {
      setError("请上传节点配置");
      return;
    }
    setBusy(true);
    try {
      const pinnedSSH = await prepareSSH(ssh, setSSH);
      const pinnedFront =
        kind === "relay" && useFront
          ? await prepareSSH(front, setFront)
          : undefined;
      // With key login the new system gets either this key or a new password.
      const ddPassword = keyLogin
        ? loginMode === "password"
          ? "new"
          : "keep"
        : passwordMode;
      const r = await post(
        "/api/tasks",
        {
          kind,
          ssh: pinnedSSH,
          ...(kind === "deploy" ? { mode: "fresh" } : {}),
          ...(kind === "relay"
            ? {
                clientConfig: config,
                remark,
                rateMbps: rate,
                ...(pinnedFront ? { front: pinnedFront } : {}),
              }
            : {}),
          ...(kind === "dd"
            ? {
                dd: {
                  confirmErase: erase,
                  portMode,
                  newPort: Number(newPort) || undefined,
                  passwordMode: ddPassword,
                  newPassword: ddPassword === "new" ? newPassword : undefined,
                  ...(keyLogin ? { loginMode } : {}),
                },
              }
            : {}),
        },
        "POST",
        { "Idempotency-Key": requestID() },
      );
      setTask(r.task || r);
      setErase(false);
      setSSH(withoutSecrets(ssh));
      setFront(withoutSecrets(front));
      setNewPassword("");
      setConfig(null);
      reload();
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <>
      {kind === "upgrade" && (
        <NodeUpgradeNotes upgrade={settings.nodeUpgrade} />
      )}
      <div
        className={`card ${kind === "upgrade" && settings.nodeUpgrade?.notes ? "mt24" : ""}`}
      >
        <QuotaBar q={q} note={node ? "与全新部署共用次数" : undefined} />
        <form onSubmit={submit}>
          {kind === "relay" && (
            <>
              <div className="step-label">
                <b>1</b>上传节点配置
              </div>
              <ConfigUpload onLoad={setConfig} loaded={!!config} />
              <div className="step-label">
                <b>2</b>填写中转服务器
              </div>
            </>
          )}
          <SSHFields
            title={kind === "relay" ? "中转服务器地址" : "服务器 IP 地址"}
            value={ssh}
            onChange={setSSH}
          />
          {(kind === "deploy" || node) && <ErrorNotice error={error} />}
          {kind === "deploy" && (
            <Notice tone="orange">
              每次均全新部署受管 MSBOOST
              组件，重新生成认证和端口；不会重装操作系统。原配置部署成功后将失效。保留原配置升级，请使用「升级节点」。
            </Notice>
          )}
          {(kind === "deploy" || kind === "upgrade") && (
            <Notice tone="orange">
              本功能仅限游戏用途，禁止用于翻墙、公共代理、违法活动或其他与游戏无关的用途。(MSBOOST
              将屏蔽部分网站)
            </Notice>
          )}
          {(kind === "deploy" || kind === "upgrade") && (
            <Notice tone="orange">
              会同时安装 fail2ban 保护服务器的 SSH：同一 IP 15 分钟内输错 5
              次密码封禁 1 天，再犯翻倍，最长 1 周。服务器已有 fail2ban
              配置时保持不变。
            </Notice>
          )}
          {kind === "fetch-config" && (
            <>
              <Notice tone="orange">
                读取节点上现有的配置，部署时网页断开没拿到配置、换了浏览器或清除了网站数据，都可以用它重新拿到同一份配置。
              </Notice>
              <Notice tone="orange">
                配置文件含有节点的连接密码，取回后请妥善保管，不要发给别人。
              </Notice>
            </>
          )}
          {kind === "relay" && (
            <>
              <div className="form-grid mt16">
                <Field
                  label="配置备注"
                  placeholder="例如：日本中转（将用于配置名称和文件名）"
                  value={remark}
                  maxLength={60}
                  onChange={(e) => setRemark(e.target.value)}
                />
                <RateSelect
                  label="中转带宽"
                  value={rate}
                  onChange={setRate}
                  settings={settings}
                  hint="每条中转的上行、下行各自限速。"
                />
              </div>
              <Check
                checked={useFront}
                onChange={(e) => setUseFront(e.target.checked)}
                label="使用自备前置机"
              />
              {useFront && (
                <div className="mt16">
                  <Notice tone="orange">
                    前置机 → 自备中转机 → MSBOOST
                    节点。请同时填写两台服务器信息。
                  </Notice>
                  <div className="mt16">
                    <SSHFields
                      title="前置机 IP 地址"
                      label="前置机登录方式"
                      value={front}
                      onChange={setFront}
                      showHelp={false}
                    />
                  </div>
                </div>
              )}
              <div className="flow">
                {[
                  "客户电脑",
                  ...(useFront ? ["自备前置机"] : []),
                  "自备中转机",
                  "MSBOOST 节点",
                ].map((x, i) => (
                  <span className="flex" key={x}>
                    {i > 0 && <ArrowRight size={13} />}
                    <span className="flow-node">{x}</span>
                  </span>
                ))}
              </div>
              <Notice>
                {`入口使用实际中转服务器的 IP；监听端口随机分配，带宽按你的选择（默认 ${rateRange(settings).fallback} Mbps）。`}
              </Notice>
            </>
          )}
          {kind === "dd" && (
            <>
              <fieldset className="fieldset">
                <legend>重装参数</legend>
                <div className="form-grid">
                  <Field label="重装系统" value="Debian 12" disabled />
                  <Select
                    label="重装后 SSH 端口"
                    value={portMode}
                    onChange={(e) => setPortMode(e.target.value)}
                  >
                    <option value="keep">保持不变</option>
                    <option value="new">输入新端口</option>
                  </Select>
                  {portMode === "new" && (
                    <Field
                      label="新 SSH 端口"
                      type="number"
                      min={1}
                      max={65535}
                      value={newPort}
                      onChange={(e) => setNewPort(e.target.value)}
                      required
                    />
                  )}
                  {!keyLogin && (
                    <Select
                      label="重装密码策略"
                      value={passwordMode}
                      onChange={(e) => setPasswordMode(e.target.value)}
                    >
                      <option value="keep">保持不变</option>
                      <option value="new">输入新密码</option>
                    </Select>
                  )}
                  {!keyLogin && passwordMode === "new" && (
                    <Field
                      label="新 root 密码"
                      type="password"
                      autoComplete="new-password"
                      value={newPassword}
                      onChange={(e) => setNewPassword(e.target.value)}
                      required
                    />
                  )}
                </div>
                {keyLogin && (
                  <div>
                    <span className="field-label">重装后登录方式</span>
                    <div className="radio-cards">
                      <label className="radio-card">
                        <input
                          type="radio"
                          name="dd-login"
                          checked={loginMode === "key"}
                          onChange={() => setLoginMode("key")}
                        />
                        <span>
                          <strong>继续使用当前密钥</strong>
                          <br />
                          <small className="muted">
                            把当前私钥对应的公钥写入新系统；新系统不设置 root
                            密码，只能用这把密钥登录。
                          </small>
                        </span>
                      </label>
                      <label className="radio-card">
                        <input
                          type="radio"
                          name="dd-login"
                          checked={loginMode === "password"}
                          onChange={() => setLoginMode("password")}
                        />
                        <span>
                          <strong>改用密码登录</strong>
                          <br />
                          <small className="muted">
                            为新系统设置新的 root 密码；新系统不再接受当前密钥。
                          </small>
                        </span>
                      </label>
                    </div>
                    {loginMode === "password" && (
                      <div className="form-grid mt16">
                        <Field
                          label="新 root 密码"
                          type="password"
                          autoComplete="new-password"
                          value={newPassword}
                          onChange={(e) => setNewPassword(e.target.value)}
                          required
                        />
                      </div>
                    )}
                  </div>
                )}
              </fieldset>
              <Notice tone="red">
                DD系统会清除服务器原有系统和数据，操作前请先备份或确保无重要数据。操作提交后请等待15分钟以上，再执行部署
                MSBOOST。
              </Notice>
              <Check
                checked={erase}
                onChange={(e) => setErase(e.target.checked)}
                required
                label="我已备份重要数据，并理解重装会清除原系统和数据"
              />
            </>
          )}
          {kind !== "deploy" && !node && <ErrorNotice error={error} />}
          {["deploy", "upgrade", "relay"].includes(kind) && (
            <Notice tone="orange">
              推荐 Debian 12 / 13。Debian 11 保留兼容，不建议新部署。其他系统暂不支持。
            </Notice>
          )}
          <div className="form-actions">
            <Button type="submit" primary disabled={busy}>
              {busy
                ? "正在提交…"
                : ({
                    deploy: "开始部署",
                    upgrade: "开始升级",
                    "fetch-config": "取回配置",
                    relay: "开始配置",
                  }[kind] ?? "开始DD")}
              <ArrowRight size={15} />
            </Button>
          </div>
        </form>
      </div>
      {["deploy", "relay"].includes(kind) && (
        <CleanupPanel
          scope={kind === "deploy" ? "msboost" : "relay"}
          user={user}
          prefillSSH={ssh}
        />
      )}
      {task && (
        <TaskDetail
          task={task}
          owner={user.id}
          save={settings.localSave !== false}
          onClose={() => setTask(null)}
        />
      )}
    </>
  );
}
// The deploy page's three ways of working on a node; the first is the form
// the page always had.
const deployModes: [string, string, string, typeof Server][] = [
  ["deploy", "全新部署", "安装节点并生成新配置", Server],
  [
    "upgrade",
    "升级节点",
    "保留配置升级，用户名、密码和端口不变",
    CircleArrowUp,
  ],
  [
    "fetch-config",
    "取回配置文件",
    "从节点读回当前配置，不改动服务器",
    FileDown,
  ],
];
export function ToolPage({
  kind,
  user,
  settings,
  onNavigate,
}: {
  kind: string;
  user: RecordData;
  settings: RecordData;
  onNavigate: (p: string) => void;
}) {
  const title = { deploy: "部署 MSBOOST", dd: "DD 系统" }[kind] || "";
  const [mode, setMode] = useState(kind);
  const where =
    mode === "fetch-config"
      ? "取回的配置和部署得到的一样，会存进当前浏览器的任务记录，请下载备份。"
      : kind === "deploy"
        ? "操作完成后下载配置，也可以在当前浏览器的任务记录里再次下载。换了浏览器或清除了网站数据，可以用「取回配置文件」从服务器重新读取。"
        : "“已执行 DD 操作”不表示操作系统已安装完成，请等待 15 分钟以上再部署。";
  return (
    <>
      <Header
        title={title}
        sub={
          kind === "deploy"
            ? "在你的VPS上部署游戏节点，并下载MSBOOST配置文件。"
            : "在线重装系统，默认保持当前 SSH 端口和登录方式。"
        }
      />
      {needsEmailGate(user, settings) ? (
        <EmailGate onNavigate={onNavigate} />
      ) : settings[kind] === false ? (
        <Notice>该功能当前由管理员关闭，已有任务仍可查看。</Notice>
      ) : (
        <>
          {kind === "deploy" && (
            <div className="mode-cards" role="tablist" aria-label="部署方式">
              {deployModes.map(([key, name, note, Icon]) => (
                <button
                  type="button"
                  role="tab"
                  key={key}
                  aria-selected={mode === key}
                  className={"mode-card " + (mode === key ? "active" : "")}
                  onClick={() => setMode(key)}
                >
                  <span className="mode-icon">
                    <Icon size={18} />
                  </span>
                  <span>
                    <strong>{name}</strong>
                    <small>{note}</small>
                  </span>
                </button>
              ))}
            </div>
          )}
          <div className="tool-layout">
            <div>
              <ToolForm kind={mode} user={user} settings={settings} />
            </div>
            <aside className="stack" style={{ alignContent: "start" }}>
              {(kind === "deploy" || kind === "dd") && (
                <LocalHint kind={kind} onNavigate={onNavigate} />
              )}
              {kind === "dd" && (
                <div className="card">
                  <h3>密钥登录说明</h3>
                  <p className="muted mt8">
                    私钥只用于本次连接，不进入任务记录，也不保存在浏览器。选择「继续使用当前密钥」时，写入新系统的是由私钥推导出的公钥，私钥本身不会写入新系统。
                  </p>
                </div>
              )}
              <div className="card">
                <h3>{kind === "dd" ? "DD 提交后" : "配置文件在哪里？"}</h3>
                <p className="muted mt8">{where}</p>
                <Button className="mt16" onClick={() => onNavigate("tasks")}>
                  查看任务记录
                </Button>
              </div>
              {kind === "deploy" && (
                <div className="card">
                  <h3>三种操作怎么选？</h3>
                  <div className="aside-list">
                    <div>
                      <span>第一次部署，或想换端口和密码</span>
                      <b>全新部署</b>
                    </div>
                    <div>
                      <span>节点要更新，原配置想继续用</span>
                      <b>升级节点</b>
                    </div>
                    <div>
                      <span>配置丢了，或部署时网页断开</span>
                      <b>取回配置文件</b>
                    </div>
                  </div>
                </div>
              )}
              <div className="card">
                <h3>操作须知</h3>
                <p className="muted mt8">
                  仅操作自己有权管理的服务器。密码、密钥和配置请妥善保管。
                </p>
                <Button
                  className="mt16"
                  onClick={() => onNavigate("tutorials")}
                >
                  公告/教程
                </Button>
              </div>
            </aside>
          </div>
        </>
      )}
    </>
  );
}
// Each previewed item in words: what it is and exactly what goes. Firewall
// entries are "ufw::PORT/PROTO" or "runtime|permanent:ZONE:PORT/PROTO".
export function cleanupItemLabel(item: RecordData): [string, string] {
  const path = String(item?.path || "");
  if (item?.kind === "firewall") {
    const [mode, zone, rule = ""] = path.split(":");
    const [port, proto = ""] = rule.split("/");
    const protocol = proto.toUpperCase();
    if (mode === "ufw") return ["防火墙", `UFW 放行规则 ${port}/${protocol}`];
    return [
      "防火墙",
      `firewalld ${mode === "permanent" ? "永久" : "运行时"}规则（区域 ${zone}）${port}/${protocol}`,
    ];
  }
  if (item?.kind === "directory") return ["目录", path];
  if (/\.service$/.test(path)) return ["服务", path];
  return ["文件", path];
}
function CleanupPanel({
  scope,
  user,
  managedTaskId = "",
  initialHost = "",
  prefillSSH,
}: {
  scope: "msboost" | "relay";
  user: RecordData;
  managedTaskId?: string;
  initialHost?: string;
  prefillSSH?: SSH;
}) {
  const [ssh, setSSH] = useState(() => ({ ...newSSH(), host: initialHost })),
    [preview, setPreview] = useState<RecordData | null>(null),
    [task, setTask] = useState<RecordData | null>(null),
    [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  const checking =
    busy || (!!preview && ["queued", "running"].includes(preview.state));
  const ready =
    preview?.state === "succeeded" &&
    !!preview.cleanup?.digest &&
    Array.isArray(preview.cleanup?.items) &&
    (preview.cleanup.items.length > 0 || !!managedTaskId);
  useEffect(() => {
    if (!preview || !["queued", "running"].includes(preview.state)) return;
    let alive = true;
    const timer = setInterval(
      () =>
        api("/api/tasks/" + preview.id)
          .then((r) => {
            if (alive) setPreview(r.task || r);
          })
          .catch((e) => {
            if (alive) setError(e.message);
          }),
      2000,
    );
    return () => {
      alive = false;
      clearInterval(timer);
    };
  }, [preview?.id, preview?.state]);
  async function submit(remove: boolean) {
    if (checking || (remove && !ready)) return;
    const checkedPreview = preview;
    setBusy(true);
    setError("");
    try {
      // An SSH form error keeps the reviewed list on screen.
      const connection = await prepareSSH(ssh, setSSH);
      // A request that is actually sent consumes this UI confirmation,
      // including an uncertain HTTP result. The server still enforces its
      // single-use token, digest and host.
      setPreview(null);
      const result = await post(
        "/api/tasks",
        {
          kind: remove ? "cleanup" : "cleanup-preview",
          ssh: connection,
          cleanup: {
            scope,
            ...(managedTaskId ? { managedTaskId } : {}),
            ...(remove
              ? {
                  previewId: checkedPreview!.id,
                  digest: checkedPreview!.cleanup.digest,
                  confirm: true,
                }
              : { confirm: false }),
          },
        },
        "POST",
        { "Idempotency-Key": requestID() },
      );
      if (remove) {
        setTask(result.task || result);
        setSSH(newSSH());
      } else setPreview(result.task || result);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }
  return (
    <details className="card mt24" data-testid="cleanup-panel">
      <summary>
        {managedTaskId
          ? "核查 / 清理本次前置机安装"
          : scope === "msboost"
            ? "卸载 MSBOOST"
            : "清理中转服务器配置"}
      </summary>
      <Notice tone="red">清理会停止相关服务并删除清单内配置。</Notice>
      {!managedTaskId && prefillSSH?.host?.trim() && (
        <div className="actions mt16">
          <Button
            className="small"
            onClick={() => {
              setSSH({
                ...newSSH(),
                ...prefillSSH,
              });
              setPreview(null);
              setError("");
            }}
          >
            复用上方服务器信息（{prefillSSH.host.trim()}）
          </Button>
        </div>
      )}
      {managedTaskId && (
        <Notice>
          只检查本次任务的前置机组件，不清理其他中转。请重新输入这台 VPS 的 SSH
          信息；空清单也需确认，确认成功后才释放待核查的线路。
        </Notice>
      )}
      <form
        onSubmit={(e) => {
          e.preventDefault();
          submit(false);
        }}
      >
        <fieldset
          style={{ border: 0, padding: 0, margin: "16px 0 0", minWidth: 0 }}
          disabled={checking}
        >
          <SSHFields
            title="服务器 IP 地址"
            showHelp={false}
            value={ssh}
            onChange={(next) => {
              setSSH(next);
              setPreview(null);
              setError("");
            }}
          />
          {!ready && (
            <Button type="submit" className="mt16" disabled={checking}>
              {checking ? "正在检查…" : "继续"}
            </Button>
          )}
        </fieldset>
      </form>
      {ready && (
        <Button
          className="mt16 danger"
          disabled={checking}
          onClick={() => void submit(true)}
        >
          确认删除
        </Button>
      )}
      {preview?.state === "succeeded" &&
        preview.cleanup?.items?.length === 0 && (
          <p className="muted mt16">未发现需要卸载的组件。</p>
        )}
      {ready && preview.cleanup.items.length > 0 && (
        <div className="mt16" data-testid="cleanup-items">
          <p>
            确认后将删除以下 {preview.cleanup.items.length} 项（来自本次检查，未列出的不会改动）：
          </p>
          <ul className="cleanup-items">
            {preview.cleanup.items.map((item: RecordData, i: number) => {
              const [kind, detail] = cleanupItemLabel(item);
              return (
                <li key={i}>
                  <Badge tone={item.kind === "firewall" ? "orange" : ""}>
                    {kind}
                  </Badge>{" "}
                  <span className="mono">{detail}</span>
                </li>
              );
            })}
          </ul>
        </div>
      )}
      {preview &&
        ["failed", "unknown", "interrupted"].includes(preview.state) && (
          <ErrorNotice
            error={[preview.message, preview.nextStep]
              .filter(Boolean)
              .join(" ")}
          />
        )}
      <ErrorNotice error={error} />
      {task && (
        <TaskDetail
          task={task}
          owner={user.id}
          save={false}
          onClose={() => setTask(null)}
        />
      )}
    </details>
  );
}
export function TasksPage({
  user,
  settings,
}: {
  user: RecordData;
  settings: RecordData;
}) {
  const isAdmin = user.role === "admin";
  const [search, setSearch] = useState(""),
    [query, setQuery] = useState(""),
    [kind, setKind] = useState(""),
    [stateFilter, setStateFilter] = useState(""),
    [now, setNow] = useState(() => Date.now());
  const params = new URLSearchParams();
  if (query) params.set("q", query);
  if (kind) params.set("kind", kind);
  const auditURL = "/api/admin/tasks" + (params.size ? "?" + params : "");
  const { data, error, loading, reload } = useData(
    isAdmin ? auditURL : "/api/tasks",
  );
  const [selected, setSelected] = useState<RecordData | null>(null),
    [message, setMessage] = useState(""),
    [files, setFiles] = useState<Record<string, boolean>>({}),
    [restoreError, setRestoreError] = useState(""),
    [restoring, setRestoring] = useState<RecordData | null>(null),
    [restoreConfig, setRestoreConfig] = useState<RecordData | null>(null);
  const rawTasks = loading || error ? [] : array(data, "tasks");
  const tasks = rawTasks.filter((t) => {
    if (!isAdmin && kind && t.kind !== kind) return false;
    if (!stateFilter) return true;
    if (stateFilter === "active")
      return t.state === "queued" || t.state === "running";
    if (stateFilter === "done")
      return t.state === "succeeded" || t.state === "executed";
    if (stateFilter === "failed")
      return ["failed", "unknown", "interrupted"].includes(t.state);
    return t.state === stateFilter;
  });
  const hasRunning = rawTasks.some((t) =>
    ["queued", "running"].includes(t.state),
  );
  useEffect(() => {
    if (!hasRunning) return;
    setNow(Date.now());
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [hasRunning]);
  useEffect(() => {
    let alive = true;
    Promise.all(
      array(data, "tasks").map(async (t) => [
        t.id,
        !!(await getLocal(user.id, t.id).catch(() => null)),
      ]),
    ).then((values) => {
      if (alive) setFiles(Object.fromEntries(values));
    });
    return () => {
      alive = false;
    };
  }, [data, user.id]);
  return (
    <>
      <Header
        title={user.role === "admin" ? "任务审计" : "任务记录"}
        sub={
          settings.localSave !== false
            ? "任务结果保存在服务器；免费配置会自动加密保存到当前浏览器，请下载备份。"
            : "自动保存已关闭；免费配置仅临时交付，请及时下载。已有本机副本不会自动删除。"
        }
      >
        <Button onClick={reload}>刷新</Button>
      </Header>
      {isAdmin && (
        <form
          className="card form-grid"
          onSubmit={(e) => {
            e.preventDefault();
            setMessage("");
            const next = search.trim();
            if (next === query) reload();
            else setQuery(next);
          }}
        >
          <Field
            label="搜索任务"
            placeholder="搜索邮箱 / 用户 ID / 任务编号 / 服务器 / 备注"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          <Select
            label="任务类型"
            value={kind}
            onChange={(e) => {
              setMessage("");
              setQuery(search.trim());
              setKind(e.target.value);
            }}
          >
            <option value="">全部类型</option>
            {Object.entries(taskKinds).map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </Select>
          <Select
            label="任务状态"
            value={stateFilter}
            onChange={(e) => setStateFilter(e.target.value)}
          >
            <option value="">全部状态</option>
            <option value="active">排队 / 执行中</option>
            <option value="done">已完成 / 已提交</option>
            <option value="failed">失败 / 异常</option>
          </Select>
          <div className="actions">
            <Button type="submit" primary>
              搜索
            </Button>
            <Button
              onClick={() => {
                setSearch("");
                setQuery("");
                setKind("");
                setStateFilter("");
                setMessage("");
              }}
            >
              清空筛选
            </Button>
          </div>
        </form>
      )}
      {!isAdmin && rawTasks.length > 0 && (
        <div className="card form-grid mb16" role="search" aria-label="筛选任务记录">
          <Select
            label="筛选类型"
            value={kind}
            onChange={(e) => setKind(e.target.value)}
          >
            <option value="">全部类型</option>
            {Object.entries(taskKinds).map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </Select>
          <Select
            label="筛选状态"
            value={stateFilter}
            onChange={(e) => setStateFilter(e.target.value)}
          >
            <option value="">全部状态</option>
            <option value="active">排队 / 执行中</option>
            <option value="done">已完成 / 已提交</option>
            <option value="failed">失败 / 异常</option>
          </Select>
        </div>
      )}
      <ErrorNotice error={error || message} />
      <Notice tone="orange">
        免费配置请下载备份。清除网站数据或更换设备后，本机配置可能无法恢复，节点配置可以到「部署
        MSBOOST →
        取回配置文件」从服务器重新读取；捐赠权益线路文件请到线路页使用“中转配置下载”。
      </Notice>
      <div className="card flush mt24">
        {!loading && !error && !tasks.length ? (
          <Empty>
            {isAdmin
              ? query || kind || stateFilter
                ? "没有符合条件的任务。请调整搜索或任务类型。"
                : "暂无任务记录。"
              : kind || stateFilter
                ? "没有符合筛选条件的任务。"
                : "还没有任务。请从一项免费工具开始。"}
          </Empty>
        ) : (
          <Table
            loading={loading}
            error={error}
            headers={[
              "任务 / 时间",
              ...(isAdmin ? ["操作用户名"] : []),
              "服务器",
              "状态",
              "配置",
              "操作",
            ]}
            rows={tasks.map((t) => [
              <>
                {taskKinds[t.kind] || t.kind}
                <small>{date(t.createdAt)}</small>
              </>,
              ...(isAdmin
                ? [
                    <>
                      <span>{t.userName || "未知用户"}</span>
                      {t.userId && <small>用户 ID：{t.userId}</small>}
                    </>,
                  ]
                : []),
              t.host,
              <>
                <Badge
                  tone={
                    ["failed", "unknown", "interrupted"].includes(t.state)
                      ? "red"
                      : "orange"
                  }
                >
                  {states[t.state] || t.state}
                </Badge>
                {taskTiming(t, now) && <small>{taskTiming(t, now)}</small>}
                {taskQueueNotice(t) && <small>{taskQueueNotice(t)}</small>}
              </>,
              noConfigKinds.includes(t.kind)
                ? "不生成配置"
                : files[t.id]
                  ? "已存当前浏览器"
                  : t.configAvailable
                    ? "临时交付可用"
                    : "本机无文件",
              <div className="actions">
                <Button onClick={() => setSelected(t)}>详情</Button>
                {!files[t.id] &&
                  t.kind !== "dd" &&
                  t.configHost &&
                  user.role !== "admin" && (
                    <Button
                      onClick={() => {
                        setRestoreError("");
                        setRestoring(t);
                        setRestoreConfig(null);
                      }}
                    >
                      导入恢复
                    </Button>
                  )}
                {files[t.id] && (
                  <>
                    <Button
                      onClick={async () => {
                        try {
                          const f = await getLocal(user.id, t.id);
                          if (f) download(f.data, f.name);
                        } catch (e) {
                          setMessage((e as Error).message);
                        }
                      }}
                    >
                      下载
                    </Button>
                    <Button
                      onClick={async () => {
                        if (
                          !confirm(
                            "删除当前浏览器中的这份配置？请确认已有下载备份。",
                          )
                        )
                          return;
                        await deleteLocal(user.id, t.id);
                        setFiles({ ...files, [t.id]: false });
                      }}
                    >
                      删除本地
                    </Button>
                  </>
                )}
              </div>,
            ])}
          />
        )}
      </div>
      {selected && (
        <TaskDetail
          owner={user.id}
          save={settings.localSave !== false}
          task={selected}
          onClose={() => {
            setSelected(null);
            reload();
          }}
        />
      )}
      {restoring && (
        <Modal
          title="导入本机配置"
          onClose={() => {
            setRestoring(null);
            setRestoreConfig(null);
            setRestoreError("");
          }}
        >
          <ConfigUpload
            onLoad={(config) => {
              setRestoreConfig(config);
              setRestoreError("");
            }}
            loaded={!!restoreConfig}
          />
          <ErrorNotice error={restoreError} />
          <Notice>
            只恢复当前浏览器中的副本，不会修改服务器。文件入口必须与原任务一致。
          </Notice>
          <Button
            primary
            className="mt16"
            onClick={async () => {
              try {
                if (!restoreConfig) throw new Error("请选择配置文件");
                const server = restoreConfig.profiles[0].servers[0];
                const host = (server.ipAddress || server.domainName || "")
                  .toLowerCase()
                  .replace(/\.$/, "");
                // ConfigUpload already checked that the first binding is TCP.
                if (
                  host !==
                    String(restoring.configHost)
                      .toLowerCase()
                      .replace(/\.$/, "") ||
                  Number(server.portBindings[0].port) !==
                    Number(restoring.configPort)
                )
                  throw new Error("文件入口与该任务不一致");
                restoreConfig.socks5Port = 10086;
                await saveLocal(
                  user.id,
                  restoring.id,
                  restoreConfig,
                  configName(restoring),
                );
                setFiles({ ...files, [restoring.id]: true });
                setRestoring(null);
                setRestoreConfig(null);
              } catch (e) {
                setRestoreError((e as Error).message);
              }
            }}
          >
            保存到当前浏览器
          </Button>
        </Modal>
      )}
    </>
  );
}
