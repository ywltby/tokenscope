import { AGENT_LABEL, type SourceStatus } from "../types";
import type { t } from "./translate";

/** 两页都按后端诊断判断故障；有可读文件的来源也可能有独立路径故障。 */
export function sourceFaultMessages(
  source: SourceStatus,
  translate: typeof t,
  order: "as-reported" | "representative-first" = "as-reported",
): string[] {
  const agent = AGENT_LABEL[source.agent] ?? source.agent;
  const faults = source.diagnostics;
  if (faults?.length) {
    const messages = faults.map((fault) => {
      const params = { agent, dir: fault.path };
      switch (fault.kind) {
        case "missing":
          return translate("dashboard.sourceMissing", params);
        case "unreadable":
          return translate("dashboard.sourceUnreadable", params);
        case "not_directory":
          return translate("dashboard.sourceNotDirectory", params);
        case "root_conflict":
          return translate("dashboard.sourceRootConflict", { ...params, peer: fault.peer });
        case "file_conflict":
          return translate("dashboard.sourceFileConflict", params);
      }
    });
    if (order === "representative-first") {
      const index = faults.findIndex((fault) => {
        if (fault.path !== source.dir) return false;
        switch (source.state) {
          case "conflict":
            return fault.kind === "root_conflict" || fault.kind === "file_conflict";
          case "inaccessible":
            return fault.kind === "unreadable" || fault.kind === "not_directory";
          case "missing":
            return fault.kind === "missing";
          default:
            return false;
        }
      });
      // 标题跟随后端选出的代表根，其余故障保留报告顺序。
      if (index > 0) messages.unshift(...messages.splice(index, 1));
    }
    return messages;
  }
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
