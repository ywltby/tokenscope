// @vitest-environment node
import { describe, expect, it, vi } from "vitest";
import { waitForFrameTheme } from "../contracts/native-ui-system.mjs";

function controlledClock() {
  let time = 0;
  const elapsed = (ms) => {
    time += ms;
  };
  return { now: () => time, pause: async (ms) => elapsed(ms), elapsed };
}

describe("原生窗口主题等待", () => {
  it("WebView 已变色时，原生旧帧不是失败，等到目标帧才通过", async () => {
    const clock = controlledClock();
    const probe = vi.fn().mockReturnValueOnce("light").mockReturnValue("dark");
    await expect(waitForFrameTheme(probe, "dark", clock)).resolves.toEqual({
      observed: "dark",
      matched: true,
    });
    expect(probe).toHaveBeenCalledTimes(2);
    expect(clock.now()).toBeGreaterThan(0);
  });

  it("过了 5 秒仍未收敛，保留最后观测值并失败", async () => {
    const clock = controlledClock();
    const remainingBudgets = [];
    const probe = (remainingMs) => {
      remainingBudgets.push(remainingMs);
      clock.elapsed(1250);
      return "light";
    };
    await expect(waitForFrameTheme(probe, "dark", clock)).resolves.toEqual({
      observed: "light",
      matched: false,
    });
    expect(clock.now()).toBeGreaterThanOrEqual(5000);
    expect(remainingBudgets[0]).toBe(5000);
    expect(remainingBudgets.at(-1)).toBeGreaterThan(0);
    expect(remainingBudgets.at(-1)).toBeLessThan(remainingBudgets[0]);
  });

  it("晚于截止点才观察到目标帧不能通过", async () => {
    const clock = controlledClock();
    const probe = () => {
      clock.elapsed(5001);
      return "dark";
    };
    await expect(waitForFrameTheme(probe, "dark", clock)).resolves.toEqual({
      observed: "dark",
      matched: false,
    });
  });

  it("验收已取消时不再访问窗口", async () => {
    const probe = vi.fn();
    await expect(
      waitForFrameTheme(probe, "dark", { isCanceled: () => true }),
    ).rejects.toMatchObject({
      kind: "scenario-canceled",
    });
    expect(probe).not.toHaveBeenCalled();
  });

  it("探测进程超时时也提供此前最后一次的原生帧", async () => {
    const clock = controlledClock();
    const probe = vi
      .fn()
      .mockReturnValueOnce("light")
      .mockImplementation(() => {
        throw new Error("ETIMEDOUT");
      });
    await expect(waitForFrameTheme(probe, "dark", clock)).rejects.toThrow(
      /last native frame=light.*ETIMEDOUT/,
    );
  });
});
