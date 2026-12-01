// 原生验收必须验证 IPC 已使用十进制字符串。不要将金额转成 JS number。
const decimal = /^(0|[1-9]\d*)(?:\.(\d*[1-9]))?(?:e-?[1-9]\d*)?$/;

export function isPositiveMoney(value) {
  if (typeof value !== "string") return false;
  const match = decimal.exec(value);
  return !!match && (match[1] !== "0" || match[2] != null);
}

export function isMoney(value) {
  return value === "0" || isPositiveMoney(value);
}
