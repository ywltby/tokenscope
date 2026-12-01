// 金额一律来自后端。主界面只做十进制 half-up 排版，浮层与单价保留原值
// 不经 number 中转。旧数值只按其现有最短十进制表示读取。

import { t } from "./translate";
import type { MoneyValue } from "../types";

export type MoneyScenario = "request" | "summary" | "unit" | "exact";

type DecimalView = { sign: string; digits: string; order: bigint };

function parseDecimal(value: MoneyValue | null | undefined): DecimalView | null {
  if (value == null || (typeof value !== "string" && typeof value !== "number")) return null;
  const raw = typeof value === "string" ? value.trim() : String(value);
  // Rust 输出（至多约 2048 个有效数字）不会超过此长度。拒绝意外的超长旧值，
  // 避免任意大的指数/补零影响展示线程。
  if (raw.length > 4096) return null;
  const match = /^([+-]?)(?:(\d+)(?:\.(\d*))?|\.(\d+))(?:[eE]([+-]?\d+))?$/.exec(raw);
  if (!match) return null;
  const fraction = match[3] ?? match[4] ?? "";
  const coefficient = ((match[2] ?? "") + fraction).replace(/^0+/, "");
  if (!coefficient) return { sign: "", digits: "0", order: 0n };
  const order = BigInt(match[5] ?? "0") + BigInt(coefficient.length - fraction.length - 1);
  // 后端金额输出有数量级上限。先限制补零范围，再生成普通十进制主读数。
  if (order < -1000n || order > 1000n) return null;
  return {
    sign: match[1] === "-" ? "-" : "",
    digits: coefficient.replace(/0+$/, ""),
    order,
  };
}

function incrementDigits(digits: string): string {
  let i = digits.length - 1;
  while (i >= 0 && digits[i] === "9") i--;
  if (i < 0) return "1" + "0".repeat(digits.length);
  return (
    digits.slice(0, i) +
    String.fromCharCode(digits.charCodeAt(i) + 1) +
    "0".repeat(digits.length - i - 1)
  );
}

/** 去掉第 keep 位以后的数位，首个舍去数位 >= 5 时给末位进一。 */
function roundDigits(digits: string, keep: number): string {
  if (keep === 0) return digits[0] >= "5" ? "1" : "0";
  if (keep >= digits.length) return digits.padEnd(keep, "0");
  const kept = digits.slice(0, keep);
  return digits[keep] >= "5" ? incrementDigits(kept) : kept;
}

function scientific({ digits, order }: DecimalView, compact: boolean): string {
  if (compact) {
    const rounded = roundDigits(digits, 3);
    if (rounded.length > 3) order++;
    digits = rounded.slice(0, 3);
  }
  const mantissa = digits.length === 1 ? digits : `${digits[0]}.${digits.slice(1)}`;
  return `${mantissa}e${order >= 0n ? "+" : ""}${order}`;
}

function exactText(value: DecimalView): string {
  const { digits, order } = value;
  if (order < -6n || order >= 21n) return scientific(value, false);
  // 只把已经限制范围的小数点位置转成数组索引，不转换金额本身。
  const point = Number(order + 1n);
  if (point <= 0) return `0.${"0".repeat(-point)}${digits}`;
  if (point >= digits.length) return digits.padEnd(point, "0");
  return `${digits.slice(0, point)}.${digits.slice(point)}`;
}

function compactText(value: DecimalView): string {
  const { digits, order } = value;
  const places = order >= 0n ? 2 : order >= -3n ? 4 : 6;
  const keep = order + BigInt(places + 1);
  const rounded = keep < 0n ? "0" : roundDigits(digits, Number(keep));
  if (rounded === "0") return scientific(value, true);
  const unscaled = rounded.padStart(places + 1, "0");
  return `${unscaled.slice(0, -places)}.${unscaled.slice(-places)}`;
}

export function formatMoney(
  v: MoneyValue | null | undefined,
  scenario: MoneyScenario = "request",
): string {
  const value = parseDecimal(v);
  if (!value) return t("dashboard.unknownTag");
  if (value.digits === "0") return "$0.00";
  const amount =
    scenario === "exact" || scenario === "unit" ? exactText(value) : compactText(value);
  return `${value.sign}$${amount}`;
}
