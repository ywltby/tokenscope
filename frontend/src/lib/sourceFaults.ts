import { AGENT_LABEL, type SourceStatus } from "../types";
import type { t } from "./translate";

/** 两页都按后端诊断判断故障；有可读文件的来源也可能有独立路径故障。 */
export function sourceFaultMessages(source: SourceStatus, translate: typeof t): string[] {
  const agent = AGENT_LABEL[source.agent] ?? source.agent;
  if (source.diagnostics?.length) {
    return source.diagnostics.map((fault) => {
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
