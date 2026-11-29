import { expectTypeOf, it } from "vitest";
import type { SourceAgentId, SourceStat } from "../types";

it("keeps source statistics aligned with all backend agent IDs", () => {
  // IPC 枚举序列化 Claude 为 claude-code，设置与查询筛选用 claude。
  expectTypeOf<SourceStat["agent"]>().toEqualTypeOf<
    Exclude<SourceAgentId, "claude"> | "claude-code"
  >();
});
