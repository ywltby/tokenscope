<script setup lang="ts">
// 业务主应用（原 App.vue；P04 拆分）：吸顶玻璃导航 + 分段控件页面/主题
// 切换 + 滚动容器。**只在隐私同意（后端 Ready）后由引导壳 App.vue 动态
// 导入**——本模块的 import 链在求值时恢复持久化偏好（主题/颜色覆盖），
// 因此不能出现在未同意的首屏路径上（静态导入会绕过 v-if）。
//
// 视觉改造不改数据流：回到汇总页仍强制刷新一次（设置页可能重建了缓存）。
import {
  computed,
  nextTick,
  onBeforeUnmount,
  onMounted,
  provide,
  ref,
  watch,
  watchEffect,
} from "vue";
import { darkTheme, NConfigProvider, NMessageProvider, type GlobalTheme } from "naive-ui";
import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import { getCurrentWindow } from "@tauri-apps/api/window";
import { useTheme, type ThemeMode, type ThemePreference } from "./composables/theme";
import { naiveThemeOverrides } from "./styles/naiveTheme";
import SegmentedControl from "./components/SegmentedControl.vue";
import PricingStatusBanner from "./components/PricingStatusBanner.vue";
import CloseConfirmDialog from "./components/CloseConfirmDialog.vue";
import Dashboard from "./views/Dashboard.vue";
import Settings from "./views/Settings.vue";
import { createSettingsPreload, SETTINGS_PRELOAD } from "./lib/settingsPreload";
import { useTokenColors } from "./composables/tokenColors";
import { useAutoHideScrollbars } from "./composables/autoHideScrollbars";
import { initTimezone } from "./composables/timezone";
import { naiveDateLocale, naiveLocale, useAppLocale, useT } from "./lib/i18n";
import { emitDataChanged } from "./lib/dataEvents";

const t = useT();
const { locale } = useAppLocale();

useAutoHideScrollbars();
const tokenColors = useTokenColors();
watchEffect(() => {
  for (const [key, color] of Object.entries(tokenColors.colors.value)) {
    document.documentElement.style.setProperty(`--ts-chart-${key.replaceAll("_", "-")}`, color);
  }
});

const settingsPreload = createSettingsPreload(invoke);
provide(SETTINGS_PRELOAD, settingsPreload);
// 首屏先挂载；只预读数据，不提前渲染隐藏的价格表（启动时机见 releaseTimezoneGate）。
const tzReady = ref(false);
/// 时区就绪 → 放行业务页 → 再启动预读。顺序固定为"业务页先、预读后"：
/// 汇总页挂载时会自查来源状态（`source_status`）等命令，若预读抢在前面，
/// 业务页自身的首次调用会落到第二次上，失败态/重试路径整体错位。`nextTick`
/// 让预读排在本次渲染（含仪表盘的 setup 与首次查询）之后。
function releaseTimezoneGate(): void {
  tzReady.value = true;
  void nextTick(() => settingsPreload.start());
}
void initTimezone().then(releaseTimezoneGate, releaseTimezoneGate);

// U03：时区就绪门控。主应用挂载（已在隐私同意之后）→ 读取设置得到时区 →
// **时区就绪后才挂载汇总页**，因此时区就绪前不会有任何查询发出（首屏
// query_begin 的 tz 一定是 settings.toml 的权威值，而不是先查一次再重发）。
// 设置页同样等就绪：否则时区下拉会先渲染默认值、读到设置后再跳变。
// 读取失败在 initTimezone 内部已降级为默认时区，这里只负责置位，绝不
// 让首屏停在空白。预读（上面）与门控共用同一次就绪回调。

const { preference, mode, setPreference, setNativeSystemTheme } = useTheme();
const theme = computed<GlobalTheme | null>(() => (mode.value === "dark" ? darkTheme : null));
// Naive UI 覆盖与 CSS token 双轨消费同一语义色；html[data-theme] 驱动
// tokens.css 的深色分支（首渲染前绑定，切换不产生首帧闪烁）。
const themeOverrides = computed(() => naiveThemeOverrides(mode.value));
watchEffect(() => {
  document.documentElement.dataset.theme = mode.value;
});
// Windows 原生标题栏不受 WebView 的 CSS 控制。跟随偏好而不是解析后的
// 明暗值，切回系统时即使当前颜色不变，也要解除原生窗口的覆盖。
if ("__TAURI_INTERNALS__" in window) {
  let themeRead = 0;
  let active = true;
  let nativeSystemReady = false;
  const reportThemeFailure = (error: unknown) => console.warn("原生窗口主题同步失败", error);
  async function readNativeSystemTheme(): Promise<void> {
    const read = ++themeRead;
    let current: ThemeMode | null = null;
    try {
      current = await getCurrentWindow().theme();
    } catch (error) {
      reportThemeFailure(error);
    }
    // 成功与失败都受同一读取代次保护。当前读取失败时清空旧值，回退到媒体查询。
    if (active && nativeSystemReady && read === themeRead && preference.value === "system") {
      setNativeSystemTheme(current === "dark" || current === "light" ? current : null);
    }
  }
  // WebView 的 prefers-color-scheme 可能与原生系统主题不同（Win10 实测）。
  // 清除覆盖后，以原生实际返回值为准；原生主题变化时再取最新值。
  const unlistenTheme = listen(
    "tauri://theme-changed",
    () => {
      if (active && nativeSystemReady && preference.value === "system") {
        void readNativeSystemTheme().catch(reportThemeFailure);
      }
    },
    { target: { kind: "Window", label: "main" } },
  ).catch(reportThemeFailure);
  onBeforeUnmount(() => {
    active = false;
    setNativeSystemTheme(null);
    void unlistenTheme.then((unlisten) => unlisten?.()).catch(reportThemeFailure);
  });
  watch(
    preference,
    async (value, _, onCleanup) => {
      themeRead += 1;
      // 主题覆盖变更后，旧的原生色不再有效。等原生窗口解除覆盖前，
      // 事件也可能反映旧覆盖，此时只信任 WebView 的媒体查询。
      nativeSystemReady = false;
      setNativeSystemTheme(null);
      let current = true;
      onCleanup(() => {
        current = false;
      });
      try {
        await getCurrentWindow().setTheme(value === "system" ? null : value);
        if (active && current && value === "system" && preference.value === value) {
          nativeSystemReady = true;
          await readNativeSystemTheme();
        }
      } catch (error) {
        reportThemeFailure(error);
      }
    },
    { immediate: true },
  );
}

const page = ref<"summary" | "settings">("summary");
// U04：切页不再强制刷新。汇总页改为 KeepAlive 保留（筛选、下钻与滚动位置
// 都留在实例里），回到页面时只在有"待刷新标记"时发起一批刷新——标记由
// useUsageQuery 累积隐藏期间的所有触发（时区变化、refreshKey、设置保存、
// usage-updated、时钟检查）。refreshKey 保留给程序触发（价格同步、设置
// 保存成功等），不再由切页递增。
// 设置页 data-changed 在来源保存、重扫、导入或价格同步后递增 refreshKey；
// 汇总页可见时立刻刷新，隐藏时只置待刷新标记。
const refreshKey = ref(0);
/// 设置页写入完成：递增 prop（可见时刷新）+ 广播文档事件（KeepAlive 停用
/// 期间也能让隐藏中的查询状态记号"下一批必须先采集"）。两个信号携带同一
/// token（递增后的 refreshKey 值），查询侧据此把"同一次变更"合并为一批，
/// 不再各自排批刷两次。
function onDataChanged(): void {
  refreshKey.value += 1;
  emitDataChanged(refreshKey.value);
}

// U04 切页保留：滚动容器在应用壳里（汇总页与设置页共用），离开某页时记录
// 它的 scrollTop，进入时恢复——否则切页会把新页面留在上一页的滚动位置。
type PageId = "summary" | "settings";
const scrollEl = ref<HTMLElement | null>(null);
const scrollPositions: Record<PageId, number> = { summary: 0, settings: 0 };
watch(page, (next, prev) => {
  if (scrollEl.value) scrollPositions[prev] = scrollEl.value.scrollTop;
  void nextTick(() => {
    if (scrollEl.value) scrollEl.value.scrollTop = scrollPositions[next] ?? 0;
  });
});

const pageOptions = computed(() => [
  { value: "summary" as const, label: t("app.pageSummary") },
  { value: "settings" as const, label: t("app.pageSettings") },
]);

const themeOptions = computed<{ value: ThemePreference; label: string; ariaLabel: string }[]>(
  () => [
    // UX02：字符图标（☀/☾）不合规范且语义不明——改用通用 SVG 插槽 +
    // 显式语义名称（"浅色模式 / 深色模式 / 跟随系统"）。
    { value: "light", label: t("app.themeLight"), ariaLabel: t("app.themeLightAria") },
    { value: "dark", label: t("app.themeDark"), ariaLabel: t("app.themeDarkAria") },
    { value: "system", label: t("app.themeSystem"), ariaLabel: t("app.themeSystemAria") },
  ],
);

// ── 启动诊断（SF06）：日志初始化降级为非阻断通知 ───────────────
// 文件日志不可用（state != ok）时提示用户；读取失败静默（非 Tauri
// 环境/测试环境），绝不因诊断失败递归报错或阻塞。
const logWarning = ref<string | null>(null);
onMounted(async () => {
  try {
    const st = await invoke<{ state: string; message: string | null }>("startup_diagnostics");
    if (st.state !== "ok" && st.message) logWarning.value = st.message;
  } catch {
    // 非 Tauri 环境：静默跳过
  }
});

// ── 关闭确认弹窗（关闭确认与配置文件计划 Task 3）──────────────
// 后端在未记忆默认动作时拦截关窗并 emit close-requested；这里弹窗
// 询问（最小化/退出/取消 + 记忆勾选），决定经 close_resolve 回传。
// AP07：已记忆默认动作的执行失败（隐藏窗口失败等）由后端 emit
// close-action-failed——窗口仍然可见，这里显示原因并保持弹窗打开，
// 用户可重试（再选一次）或取消，与未记忆路径共用同一结果处理。
const closeDialogOpen = ref(false);
type CloseActionFailure = { action?: string; reason?: string };
let unlistenClose: (() => void)[] = [];
onMounted(() => {
  const register = (event: string, handler: (payload: unknown) => void): void => {
    listen(event, handler)
      .then((un) => {
        unlistenClose.push(un);
      })
      .catch(() => {
        // 非 Tauri 环境（浏览器预览/测试）没有事件系统：静默跳过
      });
  };
  register("close-requested", () => {
    // 弹窗已开时忽略重复关闭请求（防止事件叠加）
    if (!closeDialogOpen.value) closeDialogOpen.value = true;
  });
  register("close-action-failed", (ev) => {
    const reason = (ev as { payload?: CloseActionFailure } | null)?.payload?.reason ?? "";
    closeSubmitError.value = t("app.closeFailedRetry", { message: reason });
    closeDialogOpen.value = true;
  });
});
onBeforeUnmount(() => {
  for (const un of unlistenClose) un();
  unlistenClose = [];
});

// R07：关闭决定异步执行——失败（写记忆配置/隐藏/退出前错误）时弹窗
// 保持打开并显示原因，用户可重试或取消；成功后由窗口动作结束。
const closeSubmitting = ref(false);
const closeSubmitError = ref<string | null>(null);

async function onCloseResolve(v: { minimize: boolean; remember: boolean }): Promise<void> {
  if (closeSubmitting.value) return; // 防重复提交
  closeSubmitting.value = true;
  closeSubmitError.value = null;
  try {
    await invoke("close_resolve", { minimize: v.minimize, remember: v.remember });
    closeDialogOpen.value = false;
  } catch (e) {
    closeSubmitError.value = t("app.closeFailedRetry", {
      message: e instanceof Error ? e.message : String(e),
    });
  } finally {
    closeSubmitting.value = false;
  }
}

function onCloseCancel(): void {
  if (closeSubmitting.value) return;
  closeDialogOpen.value = false;
}
</script>

<template>
  <NConfigProvider
    :theme="theme"
    :theme-overrides="themeOverrides"
    :locale="naiveLocale(locale)"
    :date-locale="naiveDateLocale(locale)"
  >
    <!-- NGlobalStyle 由引导壳 App.vue 统一提供（同一文档内只能有一份，
         否则 naive 会警告并只让第一个生效） -->
    <NMessageProvider>
      <div class="app-shell">
        <div class="ts-ambient" aria-hidden="true"></div>
        <div ref="scrollEl" class="scroll-container">
          <!-- R04 审核：导航与内容同一滚动上下文——内容滚动时从导航后方
               经过，玻璃模糊才真正有内容可透（吸顶 header 在滚动容器内） -->
          <header class="app-nav ts-glass">
            <span class="brand">
              <!-- 品牌标记：表盘/示波器意象的线性图标（DESIGN.md §3 禁 emoji 图标） -->
              <svg
                class="brand-mark"
                viewBox="0 0 24 24"
                width="18"
                height="18"
                fill="none"
                stroke="currentColor"
                stroke-width="1.5"
                stroke-linecap="round"
                aria-hidden="true"
              >
                <circle cx="12" cy="12" r="9" />
                <path d="M12 12 17.2 6.8" />
                <circle cx="12" cy="12" r="1.6" fill="currentColor" stroke="none" />
              </svg>
              TokenScope
            </span>
            <SegmentedControl
              v-model="page"
              :options="pageOptions"
              :aria-label="t('app.pageSwitch')"
            />
            <div class="spacer" />
            <SegmentedControl
              v-model="preference"
              :options="themeOptions"
              icon-only
              :aria-label="t('app.themeAria')"
              @update:model-value="setPreference"
            >
              <!-- 通用 SVG 图标插槽：装饰图形对读屏隐藏，真实名称由按钮
                   aria-label（浅色模式/深色模式/跟随系统）承载 -->
              <template #icon="{ option }">
                <svg
                  v-if="option.value === 'light'"
                  viewBox="0 0 24 24"
                  width="16"
                  height="16"
                  fill="none"
                  stroke="currentColor"
                  stroke-width="1.5"
                  stroke-linecap="round"
                >
                  <circle cx="12" cy="12" r="4.2" />
                  <path
                    d="M12 2.8v2.2M12 19v2.2M4.6 4.6l1.6 1.6M17.8 17.8l1.6 1.6M2.8 12H5M19 12h2.2M4.6 19.4l1.6-1.6M17.8 6.2l1.6-1.6"
                  />
                </svg>
                <svg
                  v-else-if="option.value === 'dark'"
                  viewBox="0 0 24 24"
                  width="16"
                  height="16"
                  fill="none"
                  stroke="currentColor"
                  stroke-width="1.5"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                >
                  <path d="M20 14.2A8.2 8.2 0 0 1 9.8 4a8.4 8.4 0 1 0 10.2 10.2z" />
                </svg>
                <svg
                  v-else
                  viewBox="0 0 24 24"
                  width="16"
                  height="16"
                  fill="none"
                  stroke="currentColor"
                  stroke-width="1.5"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                >
                  <rect x="3" y="4.5" width="18" height="12" rx="2" />
                  <path d="M8 20h8M12 16.5V20" />
                </svg>
              </template>
            </SegmentedControl>
          </header>
          <!-- 全局状态横幅：渲染在内容之前，不遮挡主体 -->
          <div class="banner-slot">
            <div v-if="logWarning" class="ts-notice" role="status">
              {{ t("app.logDegraded", { message: logWarning }) }}
            </div>
            <PricingStatusBanner />
          </div>
          <main class="app-content">
            <!-- U03：时区就绪前不挂载业务页面（时区就绪前不发任何查询） -->
            <template v-if="tzReady">
              <!-- U04：两页都由 KeepAlive 保留——汇总页的筛选、下钻、滚动位置
                   与设置页的未保存草稿都在切页后原样回来。 -->
              <KeepAlive>
                <Dashboard
                  v-if="page === 'summary'"
                  :refresh-key="refreshKey"
                  @go-settings="page = 'settings'"
                />
                <Settings v-else :refresh-key="0" @data-changed="onDataChanged" />
              </KeepAlive>
            </template>
          </main>
        </div>
        <!-- 关闭确认弹窗：未记忆默认动作时由后端触发 -->
        <CloseConfirmDialog
          :open="closeDialogOpen"
          :submitting="closeSubmitting"
          :error="closeSubmitError"
          @resolve="onCloseResolve"
          @cancel="onCloseCancel"
        />
      </div>
    </NMessageProvider>
  </NConfigProvider>
</template>

<style scoped>
.app-shell {
  isolation: isolate;
  height: 100vh;
  /* F06：主滚动容器必须有界——flex 纵向布局把 .scroll-container 约束在
     剩余视口高度内；修复前容器随内容长到全高，内部滚动失效、document
     成为第二条主滚动条，sticky 导航随文档滚走。 */
  display: flex;
  flex-direction: column;
}

.app-nav {
  position: sticky;
  top: 0;
  z-index: 10;
  height: 52px;
  display: flex;
  align-items: center;
  gap: var(--ts-space-4);
  padding: 0 var(--ts-space-8);
}

.brand {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 15px;
  font-weight: 600;
  letter-spacing: -0.01em;
  color: var(--ts-text);
}

.spacer {
  flex: 1;
}

.scroll-container {
  flex: 1;
  /* F06：min-height:0 允许 flex 子项收缩到内容以下——overflow-y:auto
     才能成为真实滚动口（默认 min-height:auto 会重新撑开容器）。 */
  min-height: 0;
  overflow-y: auto;
}

.banner-slot {
  padding: var(--ts-space-4) var(--ts-space-8) 0;
}

.app-content {
  padding: var(--ts-space-6) var(--ts-space-8);
  max-width: 1200px;
  width: 100%;
  margin: 0 auto;
  box-sizing: border-box;
}

/* 窗口接近最小宽度 980px 时左右边距降为 20px（DESIGN.md §4） */
@media (max-width: 1100px) {
  .app-nav {
    padding: 0 var(--ts-space-5);
  }
  .banner-slot {
    padding: var(--ts-space-4) var(--ts-space-5) 0;
  }
  .app-content {
    padding: var(--ts-space-5);
  }
}
</style>
