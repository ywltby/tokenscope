import { describe, expect, it, vi } from "vitest";
import { createSettingsPreload, SETTINGS_READ_COMMANDS } from "./settingsPreload";

describe("设置后台预读", () => {
  it("启动时读完所有区块，首次消费复用结果，重试重新读取", async () => {
    const read = vi.fn(async (command: string) => ({ command }));
    const preload = createSettingsPreload(read);
    preload.start();
    expect(read.mock.calls.map(([command]) => command)).toEqual([...SETTINGS_READ_COMMANDS]);
    await expect(preload.readSettings()).resolves.toMatchObject({
      settings: { command: "settings_get" },
    });
    expect(read).toHaveBeenCalledTimes(6);
    await preload.readSettings();
    expect(read).toHaveBeenCalledTimes(7);
  });

  it("进入页面复用仍在途的读取，失败可见且下次读取可恢复", async () => {
    let reject!: (reason: Error) => void;
    const pending = new Promise((_, fail) => {
      reject = fail;
    });
    const read = vi.fn(async (command: string) => (command === "settings_get" ? pending : true));
    const preload = createSettingsPreload(read);
    preload.start();
    reject(new Error("配置暂不可读"));
    await Promise.resolve();
    await expect(preload.readSettings()).rejects.toThrow("配置暂不可读");
    // start 起了 6 个读取；失败的 read 不自动重试（由调用方显式重读）→ 仍是 6
    expect(read).toHaveBeenCalledTimes(6);
    read.mockResolvedValueOnce(true);
    await expect(preload.readSettings()).resolves.toMatchObject({ settings: true });
  });
});
