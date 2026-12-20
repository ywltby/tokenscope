# 更正 ZCode、DeepSeek Harness 和 Xiaomi MiMo 图标

2026-12-20，已按用户确认的三个来源完成替换。

- ZCode 使用用户提供的 `zcode_logo_icon.svg`，与应用快捷方式的黑底白色 Z 一致。安装程序的包装盒图案仅用于区分安装器。
- DeepSeek Harness 使用用户指定的 Windows 安装包内的浅底深色鲸鱼图标。Xiaomi MiMo 使用与用户截图一致的桌面程序黑底米白色图标。只提取静态图标资源，不执行安装程序。
- 保留原始配色，矢量与位图均离线内嵌，更新构建输入清单。筛选按钮仍为 18 DIP 图标，名称、点击行为和其他应用图标不变。
- 回归检查三个图标的渲染、深浅主题、原有筛选交互和构建。同步设计说明，记录图标来源。

## 图标来源

下表记录内嵌文件的 SHA-256 前 12 位，便于对照后续版本。

| 应用 | 原始资源 | 文件 | SHA-256 前缀 |
| --- | --- | --- | --- |
| ZCode | 用户提供的 `zcode_logo_icon.svg` 原文件 | `zcode.svg` | `44b9cb325308` |
| DeepSeek Harness | [Windows x64 安装包](https://download.deepseek.com/desktop/dsh-latest-windows-x64.exe) 的 256×256 图标资源 | `deepseek-harness.png` | `c0f0d3d53c76` |
| Xiaomi MiMo | 桌面程序 26.929.292248 的 256×256 图标资源 | `mimo.png` | `115ce1adfa56` |

## 验证

- 界面回归用例覆盖三枚图标的前景和底色、九个应用及「全部」的筛选切换。另检查了 1、1.5、2 倍缩放下的深浅主题渲染。
- Windows 真窗口 `ui-visual` 使用合成数据，通过 1280×820 和 980×620 两种尺寸的深浅主题检查。本机数据目录前后校验值一致。
