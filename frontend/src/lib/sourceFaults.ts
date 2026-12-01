import { AGENT_LABEL, type SourceStatus } from "../types";
import type { t } from "./translate";

/** 两页都按后端诊断判断故障；有可读文件的来源也可能有独立路径故障。 */
export function sourceFaultMessages(source: SourceStatus, translate: typeof t): string[] {
  if (source.diagnostics?.length) return source.diagnostics;
  const agent = AGENT_LABEL[source.agent] ?? source.agent;
  const dir = source.dir;
  switch (source.state) {
    case "missing":
      return [translate("dashboard.sourceMissing", { agent, dir })];
    case "inaccessible":
      return [translate("dashboard.sourceInaccessible", { agent, dir })];
    case "conflict":
      return [
        translate("dashboard.sourceDirectoryConflict", {
          agent,
          dir,
          status: translate("settings.stateConflicted"),
        }),
      ];
    default:
      return [];
  }
}
