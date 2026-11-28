import type { RecordData } from "./api";

export const DAY_MS = 86_400_000;
export type UserSortKey =
  "balanceCents" | "days" | "trafficTotal" | "trafficUsed" | "rateMbps";
export type UserDraft = {
  email: string;
  password: string;
  role: string;
  status: string;
  onlinePaymentAllowed: string;
  balance: string;
  days: string;
  total: string;
  used: string;
  rate: string;
  level: string;
  reason: string;
};

// Convert decimal input with integer arithmetic. A partial GB never acquires
// floating-point rounding bytes; the UI accepts枫叶 only as whole units.
export function unitInteger(
  input: string,
  decimals: number,
  label: string,
): number {
  const text = input.trim();
  if (!/^\d+(?:\.\d+)?$/.test(text)) throw new Error(`${label}需为非负数字`);
  const [whole, fraction = ""] = text.split(".");
  if (fraction.length > decimals)
    throw new Error(`${label}最多保留 ${decimals} 位小数`);
  const value =
    BigInt(whole) * 10n ** BigInt(decimals) +
    BigInt(fraction.padEnd(decimals, "0") || "0");
  if (value > BigInt(Number.MAX_SAFE_INTEGER))
    throw new Error(`${label}超出可安全保存的范围`);
  return Number(value);
}

export function integerUnit(value: number, decimals: number): string {
  if (!Number.isSafeInteger(value) || value < 0) return "";
  const raw = String(value).padStart(decimals + 1, "0");
  return decimals
    ? `${raw.slice(0, -decimals)}.${raw.slice(-decimals)}`.replace(
        /\.?0+$/,
        "",
      ) || "0"
    : raw;
}

export function remainingDays(user: RecordData, now = Date.now()): number {
  return Math.max(0, (Number(user.expiresAt || 0) - now) / DAY_MS);
}

export function userDraft(
  user: RecordData | null,
  now = Date.now(),
): UserDraft {
  return {
    email: user?.email || "",
    password: "",
    role: user?.role === "admin" ? "admin" : "member",
    status: user?.status || "active",
    onlinePaymentAllowed:
      user?.onlinePaymentAllowed === true ? "true" : "false",
    balance: integerUnit(Math.trunc(Number(user?.balanceCents || 0) / 100), 0),
    days: user ? remainingDays(user, now).toFixed(2) : "0",
    total: integerUnit(Number(user?.trafficTotal || 0), 9),
    used: integerUnit(Number(user?.trafficUsed || 0), 9),
    rate: String(user?.rateMbps || 1),
    level: String(user?.level || 1),
    reason: "管理员调整",
  };
}

export function userPatch(
  original: RecordData | null,
  baseline: UserDraft,
  draft: UserDraft,
  now = Date.now(),
): RecordData {
  const patch: RecordData = {};
  for (const key of ["email", "role", "status"] as const)
    if (!original || draft[key] !== baseline[key])
      patch[key] = draft[key].trim();
  if (draft.password) patch.password = draft.password;
  if (!original || draft.onlinePaymentAllowed !== baseline.onlinePaymentAllowed)
    patch.onlinePaymentAllowed = draft.onlinePaymentAllowed === "true";
  if (!original && !draft.password) throw new Error("新增用户必须设置密码");
  if (!original || draft.balance !== baseline.balance) {
    const balance = unitInteger(draft.balance, 0, "枫叶");
    if (balance > Math.floor(Number.MAX_SAFE_INTEGER / 100))
      throw new Error("枫叶超出可安全保存的范围");
    patch.balanceCents = balance * 100;
  }
  for (const [field, key, decimals, label] of [
    ["total", "trafficTotal", 9, "总流量（GB）"],
    ["used", "trafficUsed", 9, "已用流量（GB）"],
    ["rate", "rateMbps", 0, "速率（Mbps）"],
  ] as const) {
    if (!original || draft[field] !== baseline[field])
      patch[key] = unitInteger(draft[field], decimals, label);
  }
  if (!original || draft.level !== baseline.level) {
    const level = unitInteger(draft.level, 0, "权益等级");
    if (level < 1 || level > 3) throw new Error("权益等级须为 L1、L2 或 L3");
    patch.level = level;
  }
  // Crucially, do not send a recalculated deadline when only identity or other
  // fields changed. The displayed rounded day count is not the stored deadline.
  if (!original || draft.days !== baseline.days) {
    const microDays = unitInteger(draft.days, 6, "剩余天数");
    const duration =
      (BigInt(microDays) * BigInt(DAY_MS) + 500_000n) / 1_000_000n;
    const expiry = microDays === 0 ? 0n : BigInt(now) + duration;
    if (expiry > BigInt(Number.MAX_SAFE_INTEGER))
      throw new Error("剩余天数超出可安全保存的范围");
    patch.expiresAt = Number(expiry);
  }
  if ((patch.rateMbps ?? original?.rateMbps ?? 1) < 1)
    throw new Error("速率至少为 1 Mbps");
  if (
    (patch.trafficUsed ?? original?.trafficUsed ?? 0) >
    (patch.trafficTotal ?? original?.trafficTotal ?? 0)
  )
    throw new Error("已用流量不能超过总流量");
  if (
    patch.balanceCents !== undefined &&
    patch.balanceCents !== (original?.balanceCents ?? 0) &&
    !draft.reason.trim()
  )
    throw new Error("调整枫叶请填写原因");
  if (draft.reason.trim()) patch.reason = draft.reason.trim();
  return patch;
}

// The server answers 409 when a save would restore or extend a holder past a
// full seat limit. Only then may the administrator retry with an explicit,
// reasoned override; the server audits it when it is actually used.
export function seatConflict(error: unknown): string {
  const status = (error as { status?: number } | null)?.status;
  return status === 409 ? String((error as Error).message || "") : "";
}

export function withSeatOverride(patch: RecordData, force: boolean): RecordData {
  if (!force) return patch;
  if (!String(patch.reason || "").trim())
    throw new Error("超额保存必须填写调整原因");
  return { ...patch, forceExceedSeats: true };
}

export function sortedUsers(
  users: RecordData[],
  key: UserSortKey,
  direction: "asc" | "desc",
  now = Date.now(),
): RecordData[] {
  const value = (u: RecordData) =>
    key === "days" ? remainingDays(u, now) : Number(u[key] || 0);
  return [...users].sort((a, b) => {
    const diff = value(a) - value(b);
    if (diff) return direction === "asc" ? diff : -diff;
    return String(a.email).localeCompare(String(b.email), "zh-CN");
  });
}
