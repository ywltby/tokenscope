// U06（UI 调整计划 2026-10-13）：自动读取间隔——唯一来源 `settings.toml`。
//
// 后端后台线程按 `collect_interval_secs` 定时采集并发出 `usage-updated`；
// 界面只负责展示与保存这个值（自动刷新本身由事件与时钟检查驱动，不按间隔
// 轮询）。写入走 U03 的串行保存队列（`lib/settingQueue`）：同一时刻只有一个
// 保存在途、在途选择只留最新、全部失败且无待保存值时回滚到最后落盘值并暴露
// 局部错误。取值只用后端白名单那六档，界面文案 `5 秒 / 10 秒 / 30 秒 /
// 1 分钟 / 5 分钟 / 10 分钟`。
//
// 启动时复用时区初始化的 settings_get 结果 adopt 间隔；设置页后续读取时
// 再 adopt 最新值。本模块不额外发启动读取，尚无成功读取时用缺省 300。
import { computed, type Ref, type WritableComputedRef } from "vue";
import { invoke } from "@tauri-apps/api/core";
import { createSettingQueue } from "../lib/settingQueue";
import { t } from "../lib/translate";

/** 缺省间隔（秒）：与后端 `collect_interval_secs` 缺省一致。 */
export const DEFAULT_COLLECT_INTERVAL_SECS = 300;

/** 可选值白名单 + 界面文案（后端只接受这六个值）。 */
// i18n：`label` 是 getter，读取时按当前语言解析（值域与顺序不变）。
export const COLLECT_INTERVAL_OPTIONS: { label: string; value: number }[] = [
  {
    get label() {
      return t("settings.intervalSecs", { secs: 5 });
    },
    value: 5,
  },
  {
    get label() {
      return t("settings.intervalSecs", { secs: 10 });
    },
    value: 10,
  },
  {
    get label() {
      return t("settings.intervalSecs", { secs: 30 });
    },
    value: 30,
  },
  {
    get label() {
      return t("settings.intervalMins", { mins: 1 });
    },
    value: 60,
  },
  {
    get label() {
      return t("settings.intervalMins", { mins: 5 });
    },
    value: 300,
  },
  {
    get label() {
      return t("settings.intervalMins", { mins: 10 });
    },
    value: 600,
  },
];

const ALLOWED_SECS: readonly number[] = COLLECT_INTERVAL_OPTIONS.map((o) => o.value);

/** 间隔文案（状态胶囊的悬停提示与设置页下拉共用同一映射）。 */
export function collectIntervalText(secs: number): string {
  return (
    COLLECT_INTERVAL_OPTIONS.find((o) => o.value === secs)?.label ??
    t("settings.intervalSuffix", { secs })
  );
}

/** 是否属于后端白名单（设置文件里的脏值不得带进请求）。 */
export function isAllowedCollectInterval(value: unknown): value is number {
  return typeof value === "number" && ALLOWED_SECS.includes(value);
}

function saveCollectInterval(secs: number): Promise<number | null> {
  scheduleReadAfterOverlappingSave();
  return invoke<number | null>("settings_set_collect_interval", { secs });
}

const queue = createSettingQueue<number>({
  save: saveCollectInterval,
  persisted: DEFAULT_COLLECT_INTERVAL_SECS,
  // 与读取重叠且保存失败，不能用旧基线跳过用户最后选中的值。
  shouldSaveEqualAfterFailure: () => recoveryScheduled,
});

let writeRevision = 0;
let readSequence = 0;
let lastAdoptedRead = 0;
const pendingReads = new Set<number>();
let recoveryScheduled = false;

function scheduleReadAfterOverlappingSave(): void {
  if (recoveryScheduled || !queue.saving.value || pendingReads.size === 0) return;
  recoveryScheduled = true;
  void readAfterFailedSave();
}

async function readAfterFailedSave(): Promise<void> {
  // 等待全部排队选择保存完毕。后续选择保存成功时，无需补读。
  await queue.idle();
  recoveryScheduled = false;
  if (queue.error.value == null) return;
  try {
    const read = await readSettingsWithCollectInterval(() =>
      invoke<IntervalSettings>("settings_get"),
    );
    read.adoptInterval({ preserveError: true });
  } catch {
    // 补读失败时保留原回滚值与保存错误，不再重试。
  }
}

const intervalSecs = computed<number>({
  get: () => queue.value.value,
  set: (v) => {
    // 空闲时重选当前值没有写入意图，不作废读取，也不清除保存错误。
    if (!queue.saving.value && v === queue.value.value) return;
    writeRevision++;
    queue.set(v);
  },
});

type IntervalSettings = { collect_interval_secs?: unknown } | null;

export type SettingsWithCollectInterval<T> = {
  settings: T;
  adoptInterval: (options?: { preserveError?: boolean }) => void;
};

/** 在实际发起读取时记录代次。预读即使晚消费，也不能当成保存后的新读取。 */
export async function readSettingsWithCollectInterval<T extends IntervalSettings>(
  read: () => Promise<T>,
): Promise<SettingsWithCollectInterval<T>> {
  const sequence = ++readSequence;
  const revision = writeRevision;
  const startedDuringSave = queue.saving.value;
  pendingReads.add(sequence);
  scheduleReadAfterOverlappingSave();
  let settings: T;
  try {
    settings = await read();
  } finally {
    pendingReads.delete(sequence);
  }
  return {
    settings,
    adoptInterval(options) {
      if (startedDuringSave || revision !== writeRevision || sequence <= lastAdoptedRead) return;
      lastAdoptedRead = sequence;
      // 已被新结果取代的慢请求不再算作下一次保存的重叠读取。
      for (const pendingSequence of pendingReads) {
        if (pendingSequence < sequence) pendingReads.delete(pendingSequence);
      }
      const value = settings?.collect_interval_secs;
      queue.adopt(isAllowedCollectInterval(value) ? value : DEFAULT_COLLECT_INTERVAL_SECS, options);
    },
  };
}

export function useCollectInterval(): {
  /** 当前间隔（显示值 = 用户最新选择）；写入即入队串行保存。 */
  intervalSecs: WritableComputedRef<number>;
  /** 是否有保存请求在途（显示「保存中…」）。 */
  saving: Ref<boolean>;
  /** 最近一次保存失败的原因（成功后清空）。 */
  error: Ref<string | null>;
  /** 等待队列排空（含失败回滚已完成）。 */
  idle: () => Promise<void>;
} {
  return {
    intervalSecs,
    saving: queue.saving,
    error: queue.error,
    idle: () => queue.idle(),
  };
}

/** 测试钩子：重置模块级单例（队列基线回缺省值）。 */
export function resetCollectIntervalForTests(): void {
  lastAdoptedRead = readSequence;
  pendingReads.clear();
  queue.resetForTests(DEFAULT_COLLECT_INTERVAL_SECS);
}
