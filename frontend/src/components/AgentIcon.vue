<script setup lang="ts">
import { computed } from "vue";
import antigravityUrl from "../assets/icons/antigravity-icon__full-color.svg?no-inline";
import claudeSvg from "../assets/icons/claude.svg?raw";
import openaiSvg from "../assets/icons/openai.svg?raw";
import googlegeminiSvg from "../assets/icons/googlegemini.svg?raw";
import workbuddyUrl from "../assets/icons/workbuddy.svg?no-inline";

/** 原色图标作独立图片加载，避免 SVG 蒙版与滤镜的标识在页面内重复。 */
function imageSvg(url: string, size: number): string {
  return `<svg viewBox="0 0 ${size} ${size}" xmlns="http://www.w3.org/2000/svg"><image href="${url}" width="${size}" height="${size}"/></svg>`;
}
const workbuddySvg = imageSvg(workbuddyUrl, 40);

/** 品牌图标；all 为通用四宫格。 */
const ICONS: Record<string, string> = {
  claude: claudeSvg,
  openai: openaiSvg,
  googlegemini: googlegeminiSvg,
  workbuddy: workbuddySvg,
  "workbuddy-ai": workbuddySvg,
  "antigravity-cli": imageSvg(antigravityUrl, 180),
  all: `<svg viewBox="0 0 24 24" fill="currentColor" xmlns="http://www.w3.org/2000/svg"><rect x="3" y="3" width="8" height="8" rx="2"/><rect x="13" y="3" width="8" height="8" rx="2"/><rect x="3" y="13" width="8" height="8" rx="2"/><rect x="13" y="13" width="8" height="8" rx="2"/></svg>`,
};

const props = defineProps<{ name: string; size?: number }>();

const svg = computed(() => ICONS[props.name] ?? ICONS.all);
const box = computed(() => `${props.size ?? 20}px`);
</script>

<template>
  <span class="agent-icon" :style="{ width: box, height: box }" v-html="svg" />
</template>

<style scoped>
.agent-icon {
  vertical-align: middle;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.agent-icon :deep(svg) {
  width: 100%;
  height: 100%;
  display: block;
}
</style>
