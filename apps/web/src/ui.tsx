import React, { useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  X,
  Info,
  LoaderCircle,
  Check as CheckIcon,
  Copy,
  GripVertical,
} from "lucide-react";
import DOMPurify from "dompurify";
import { renderMarkdown } from "./markdown";
import { api, APIError, copyText, RecordData } from "./api";
export const money = (n: number = 0) => (n / 100).toFixed(2);
export const leaves = (cents: number = 0) =>
  String(Math.trunc((Number(cents) || 0) / 100));
export const date = (n: number | string) =>
  n ? new Date(n).toLocaleString("zh-CN", { hour12: false }) : "—";
export const gb = (n: number = 0) => (n / 1e9).toFixed(2);
export function Maple() {
  return (
    <svg
      viewBox="0 0 64 64"
      fill="none"
      width="24"
      height="26"
      aria-hidden="true"
    >
      <path
        d="M5 31a27 27 0 0 0 54 0"
        stroke="#000000"
        strokeWidth="2.5"
        strokeLinecap="round"
      />
      <path
        d="M204 24C197 49 182 83 168 78C160 98 157 124 132 118C142 144 154 190 141 198C126 204 95 187 79 174C66 189 44 197 21 193C38 213 49 230 46 254C64 254 94 262 101 277C111 293 88 317 80 330C105 327 129 336 146 346C165 344 191 328 201 318C201 339 199 360 191 378C186 391 200 393 204 384C211 364 213 339 210 319C225 332 245 341 264 346C284 335 309 329 330 330C315 312 303 294 307 279C312 262 338 254 361 253C358 234 369 210 384 193C363 194 342 187 331 174C308 187 276 205 265 198C253 191 268 143 276 119C256 126 245 96 241 78C225 85 211 49 204 24Z"
        transform="translate(9 3) scale(.115)"
        fill="#ffffff"
        stroke="#000000"
        strokeWidth="17.4"
        strokeLinejoin="round"
      />
    </svg>
  );
}
export function Brand() {
  return (
    <div className="brand">
      <Maple />
      <div>
        MSBOOST<small>YOUR SERVER. YOUR ROUTE.</small>
      </div>
    </div>
  );
}
export function Button({
  children,
  primary = false,
  ...props
}: React.ButtonHTMLAttributes<HTMLButtonElement> & { primary?: boolean }) {
  return (
    <button
      {...props}
      className={`btn ${primary ? "primary" : ""} ${props.className || ""}`}
      type={props.type || "button"}
    >
      {children}
    </button>
  );
}
export function Notice({
  children,
  tone = "",
}: {
  children: React.ReactNode;
  tone?: string;
}) {
  return (
    <div
      className={`notice ${tone}`}
      role={tone === "red" ? "alert" : undefined}
    >
      <Info size={17} />
      <div>{children}</div>
    </div>
  );
}
export function Field({
  label,
  hint,
  ...props
}: React.InputHTMLAttributes<HTMLInputElement> & {
  label: string;
  hint?: string;
}) {
  return (
    <label className="field">
      <span>{label}</span>
      <input {...props} />
      {hint && <small>{hint}</small>}
    </label>
  );
}
export function Select({
  label,
  children,
  ...props
}: React.SelectHTMLAttributes<HTMLSelectElement> & { label: string }) {
  return (
    <label className="field">
      <span>{label}</span>
      <select {...props}>{children}</select>
    </label>
  );
}
// className styles the whole row (label), not only the checkbox.
export function Check({
  label,
  className = "",
  ...props
}: React.InputHTMLAttributes<HTMLInputElement> & { label: React.ReactNode }) {
  return (
    <label className={`check ${className}`.trim()}>
      <input type="checkbox" {...props} />
      <span>{label}</span>
    </label>
  );
}
// The orange second line keeps the full hero size. A longer first line is
// scaled down to the second line's rendered width, so the title never overhangs
// whatever text the administrator chooses.
export function HeroTitle({
  first,
  second,
}: {
  first: string;
  second?: string;
}) {
  const firstLine = useRef<HTMLSpanElement>(null),
    secondLine = useRef<HTMLSpanElement>(null);
  useLayoutEffect(() => {
    let live = true;
    const width = (element: HTMLElement) => {
      const range = document.createRange();
      range.selectNodeContents(element);
      return range.getBoundingClientRect().width;
    };
    const balance = () => {
      const top = firstLine.current,
        bottom = secondLine.current;
      if (!live || !top) return;
      top.style.fontSize = "";
      if (!bottom) return;
      const topWidth = width(top),
        bottomWidth = width(bottom);
      if (topWidth > bottomWidth && topWidth > 0)
        top.style.fontSize = `${Math.max(0.5, bottomWidth / topWidth).toFixed(3)}em`;
    };
    balance();
    document.fonts?.ready.then(balance).catch(() => {});
    return () => {
      live = false;
    };
  }, [first, second]);
  return (
    <h1 className="v4-hero-title">
      <span className="v4-hero-line" ref={firstLine}>
        {first}
      </span>
      {second && (
        <span className="v4-hero-line orange" ref={secondLine}>
          {second}
        </span>
      )}
    </h1>
  );
}
export function Header({
  title,
  sub,
  children,
}: {
  title: string;
  sub?: string;
  children?: React.ReactNode;
}) {
  return (
    <div className="page-heading">
      <div>
        <div className="eyebrow">MSBOOST WORKSPACE</div>
        <h1>{title}</h1>
        {sub && <p>{sub}</p>}
      </div>
      {children && <div className="page-heading-actions">{children}</div>}
    </div>
  );
}
export function Empty({
  children = "暂无记录",
}: {
  children?: React.ReactNode;
}) {
  return (
    <div className="empty">
      <Info size={26} />
      <p>{children}</p>
    </div>
  );
}
export function Badge({
  children,
  tone = "",
}: {
  children: React.ReactNode;
  tone?: string;
}) {
  return <span className={`badge ${tone}`}>{children}</span>;
}
export function CopyButton({
  text = "",
  onCopy,
  label = "复制",
  copiedLabel = "已复制 ✓",
  className = "",
  onError,
  ...props
}: Omit<React.ButtonHTMLAttributes<HTMLButtonElement>, "onError" | "onCopy"> & {
  text?: string;
  onCopy?: () => Promise<void>;
  label?: string;
  copiedLabel?: string;
  onError?: (msg: string) => void;
}) {
  const [copied, setCopied] = useState(false);
  const timer = useRef<number | null>(null);
  useEffect(() => {
    return () => {
      if (timer.current !== null) window.clearTimeout(timer.current);
    };
  }, []);
  return (
    <Button
      {...props}
      className={className}
      onClick={async (e) => {
        props.onClick?.(e);
        try {
          if (onCopy) await onCopy();
          else await copyText(text);
          setCopied(true);
          if (timer.current !== null) window.clearTimeout(timer.current);
          timer.current = window.setTimeout(() => setCopied(false), 2000);
        } catch (err) {
          onError?.((err as Error).message || "复制失败");
        }
      }}
    >
      {copied ? <CheckIcon size={14} /> : <Copy size={14} />}
      {copied ? copiedLabel : label}
    </Button>
  );
}
export function ConfirmModal({
  title,
  message,
  confirmLabel = "确认",
  danger = false,
  busy = false,
  onConfirm,
  onClose,
  children,
}: {
  title: string;
  message: React.ReactNode;
  confirmLabel?: string;
  danger?: boolean;
  busy?: boolean;
  onConfirm: () => void | Promise<void>;
  onClose: () => void;
  children?: React.ReactNode;
}) {
  return (
    <Modal title={title} onClose={onClose}>
      <div className="mb16">{message}</div>
      {children}
      <div className="form-actions">
        <Button disabled={busy} onClick={onClose}>
          取消
        </Button>
        <Button
          primary={!danger}
          className={danger ? "danger" : ""}
          disabled={busy}
          onClick={() => void onConfirm()}
        >
          {busy ? "处理中…" : confirmLabel}
        </Button>
      </div>
    </Modal>
  );
}
const tableDragMime = "application/x-msboost-table-row";

export function DragHandle({
  disabled = false,
  title = "拖动调整顺序",
}: {
  disabled?: boolean;
  title?: string;
}) {
  return (
    <span
      data-drag-handle="true"
      draggable={!disabled}
      title={disabled ? "当前不可拖动排序" : title}
      className={`drag-handle${disabled ? " disabled" : ""}`}
    >
      <GripVertical size={14} aria-hidden="true" />
    </span>
  );
}

export function Table({
  headers,
  labels,
  rows,
  rowKeys,
  onReorder,
  dragDisabled = false,
  loading = false,
  error = "",
}: {
  headers: React.ReactNode[];
  labels?: string[];
  rows: React.ReactNode[][];
  rowKeys?: string[];
  onReorder?: (fromIndex: number, toIndex: number) => void;
  dragDisabled?: boolean;
  loading?: boolean;
  error?: string;
}) {
  const dragKeyRef = useRef<string | null>(null);
  const [dragKey, setDragKey] = useState<string | null>(null);
  const [dragOverKey, setDragOverKey] = useState<string | null>(null);
  const canDrag = !!onReorder && !dragDisabled && rows.length > 1;
  const effectiveKeys = rows.map((_, i) => rowKeys?.[i] ?? String(i));
  const cellLabel = (index: number): string => {
    if (labels && typeof labels[index] === "string") return labels[index];
    const h = headers[index];
    return typeof h === "string" || typeof h === "number" ? String(h) : "";
  };
  return (
    <div className="table-wrap">
      <table>
        <thead>
          <tr>
            {headers.map((h, i) => (
              <th key={i}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((cells, i) => {
            const rowKey = effectiveKeys[i];
            const rowClass = canDrag
              ? [
                  dragKey === rowKey ? "row-dragging" : "",
                  dragOverKey === rowKey &&
                  dragKey !== null &&
                  dragKey !== rowKey
                    ? "row-drag-over"
                    : "",
                ]
                  .filter(Boolean)
                  .join(" ") || undefined
              : undefined;
            return (
              <tr
                key={rowKey}
                className={rowClass}
                onDragStart={(e) => {
                  if (!canDrag) return;
                  const target = e.target as HTMLElement | null;
                  if (!target || !target.closest("[data-drag-handle]")) {
                    return;
                  }
                  dragKeyRef.current = rowKey;
                  setDragKey(rowKey);
                  setDragOverKey(rowKey);
                  e.dataTransfer.effectAllowed = "move";
                  try {
                    e.dataTransfer.setData(tableDragMime, rowKey);
                    e.dataTransfer.setDragImage?.(e.currentTarget, 24, 20);
                  } catch {
                    // Some synthetic drag events omit mutable dataTransfer.
                  }
                }}
                onDragOver={(e) => {
                  if (!canDrag || dragKeyRef.current === null) return;
                  e.preventDefault();
                  e.dataTransfer.dropEffect = "move";
                  if (dragOverKey !== rowKey) {
                    setDragOverKey(rowKey);
                  }
                }}
                onDrop={(e) => {
                  if (!canDrag || dragKeyRef.current === null) return;
                  e.preventDefault();
                  const fromKey = dragKeyRef.current;
                  dragKeyRef.current = null;
                  setDragKey(null);
                  setDragOverKey(null);
                  const from = effectiveKeys.indexOf(fromKey);
                  if (from >= 0 && from < rows.length && from !== i) {
                    onReorder?.(from, i);
                  }
                }}
                onDragEnd={() => {
                  dragKeyRef.current = null;
                  setDragKey(null);
                  setDragOverKey(null);
                }}
              >
                {cells.map((c, j) => {
                  const label = cellLabel(j);
                  return (
                    <td key={j} data-label={label || undefined}>
                      {c}
                    </td>
                  );
                })}
              </tr>
            );
          })}
        </tbody>
      </table>
      {!rows.length && (loading ? <Loading /> : error ? null : <Empty />)}
    </div>
  );
}
// Links to other sites open in a new tab; images load when scrolled to.
DOMPurify.addHook("afterSanitizeAttributes", (node) => {
  const el = node as Element;
  if (el.nodeName === "A") {
    const href = el.getAttribute("href") || "";
    let external = false;
    try {
      const url = new URL(href, location.href);
      external = /^https?:$/.test(url.protocol) && url.host !== location.host;
    } catch {
      // Unparseable links stay as written.
    }
    if (external) {
      el.setAttribute("target", "_blank");
      el.setAttribute("rel", "noopener noreferrer");
    } else el.removeAttribute("target");
  }
  if (el.nodeName === "IMG") el.setAttribute("loading", "lazy");
});
export function Markdown({ text }: { text: string }) {
  return (
    <div
      className="markdown"
      dangerouslySetInnerHTML={{
        __html: DOMPurify.sanitize(renderMarkdown(text), {
          FORBID_TAGS: ["style", "iframe", "form", "input", "svg"],
          FORBID_ATTR: ["style"],
          ADD_ATTR: ["rel"],
        }),
      }}
    />
  );
}
export function Modal({
  title,
  children,
  onClose,
}: {
  title: string;
  children: React.ReactNode;
  onClose: () => void;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const previous = document.activeElement as HTMLElement;
    const dialog = ref.current;
    // StrictMode runs this twice; showModal() on an open dialog throws.
    if (dialog && !dialog.open) dialog.showModal();
    return () => {
      if (dialog?.open) dialog.close();
      previous?.focus();
    };
  }, []);
  return (
    <dialog
      ref={ref}
      className="production-modal"
      onCancel={onClose}
      onClick={(e) => {
        if (e.target === ref.current) onClose();
      }}
    >
      <div className="between modal-heading">
        <h2>{title}</h2>
        <Button aria-label="关闭窗口" onClick={onClose}>
          <X size={18} />
        </Button>
      </div>
      {children}
    </dialog>
  );
}
// Polls only while the tab is visible and refreshes once when it becomes
// visible again; a hidden tab sends nothing. The latest callback is used
// without restarting the timer. A null interval disables polling.
export function useVisibleInterval(callback: () => void, ms: number | null) {
  const saved = useRef(callback);
  saved.current = callback;
  useEffect(() => {
    if (ms === null) return;
    const tick = () => {
      if (!document.hidden) saved.current();
    };
    const timer = window.setInterval(tick, ms);
    document.addEventListener("visibilitychange", tick);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", tick);
    };
  }, [ms]);
}

export function useData<T = RecordData>(url: string | null) {
  const [data, setData] = useState<T | null>(null),
    [error, setError] = useState(""),
    // HTTP status of the failed read (0 for a network error), so a page
    // can tell "not found" from "the server failed".
    [errorStatus, setErrorStatus] = useState(0),
    [loading, setLoading] = useState(true),
    [revision, setRevision] = useState(0);
  useEffect(() => {
    let current = true;
    if (!url) {
      setLoading(false);
      return;
    }
    setLoading(true);
    api<T>(url)
      .then((d) => {
        if (current) {
          setData(d);
          setError("");
          setErrorStatus(0);
        }
      })
      .catch((e) => {
        if (!current) return;
        setError(e.message);
        setErrorStatus(e instanceof APIError ? e.status : 0);
      })
      .finally(() => {
        if (current) setLoading(false);
      });
    return () => {
      current = false;
    };
  }, [url, revision]);
  return {
    data,
    error,
    errorStatus,
    loading,
    reload: () => setRevision((x) => x + 1),
    setData,
  };
}
export function bytes(value: number) {
  if (!Number.isFinite(value) || value < 0) return "未知";
  if (value < 1024) return `${value} B`;
  if (value < 1048576) return `${(value / 1024).toFixed(1)} KiB`;
  return `${(value / 1048576).toFixed(2)} MiB`;
}
export function Loading() {
  return (
    <div className="empty" role="status">
      <LoaderCircle className="spin" size={24} />
      正在读取…
    </div>
  );
}
export function AsyncForm({
  resetKey,
  onSubmit,
  children,
  label = "保存",
  onDone,
}: {
  resetKey?: string;
  onSubmit: (f: FormData) => Promise<unknown>;
  children: React.ReactNode;
  label?: string;
  onDone?: () => void;
}) {
  const [busy, setBusy] = useState(false),
    [error, setError] = useState(""),
    [success, setSuccess] = useState(false);
  // Clear feedback from an earlier submission without remounting focused inputs.
  useEffect(() => {
    setError("");
    setSuccess(false);
  }, [resetKey]);
  return (
    <form
      onSubmit={async (e) => {
        e.preventDefault();
        if (busy) return;
        setBusy(true);
        setError("");
        setSuccess(false);
        const f = new FormData(e.currentTarget);
        try {
          await onSubmit(f);
          setSuccess(true);
          onDone?.();
        } catch (e) {
          setError((e as Error).message);
        } finally {
          setBusy(false);
        }
      }}
    >
      {children}
      {error && (
        <div className="mt16">
          <Notice tone="red">{error}</Notice>
        </div>
      )}
      {success && (
        <div className="mt16">
          <Notice tone="green">操作已完成</Notice>
        </div>
      )}
      <div className="form-actions">
        <Button type="submit" primary disabled={busy}>
          {busy ? "正在处理…" : label}
        </Button>
      </div>
    </form>
  );
}
export function ErrorNotice({ error }: { error: string }) {
  return error ? <Notice tone="red">{error}</Notice> : null;
}
