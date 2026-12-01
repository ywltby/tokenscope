import { randomUUID } from "node:crypto";
import path from "node:path";

export function freshNativeRoot(scenario, temp) {
  const nonce = randomUUID().slice(0, 8);
  // 只有 combo 用真实长来源路径量测 620 DIP 下的设置页换行。其他场景给深层夹具留足回收路径预算。
  const prefix =
    scenario === "combo"
      ? "tokenscope-native-acceptance-workspace-monorepo-combo-"
      : "tokenscope-native-";
  return path.join(temp, `${prefix}${nonce}`);
}
