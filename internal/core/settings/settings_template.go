package settings

const settingsHeader = `# TokenScope 设置文件（GUI 设置页与手工编辑共用；可直接编辑，保存后对下一次读取生效）
# 注意：GUI 保存会重写整个文件，自定义注释会丢失。
# 本文件专属于 TokenScope：GUI 保存会删除本程序不认识的字段/表，请勿把
# 其它工具的配置写在这里（读取时未知键被忽略仅是向前兼容，不承诺保留）。
`

const settingsTemplate = `# TokenScope 设置文件（~/.tokenscope/settings.toml）
# ─────────────────────────────────────────────────────────
# 本文件是图形设置页的唯一事实源：页面上的修改会写回这里，
# 手动编辑保存后同样立即生效（每次读取都从磁盘加载）。
# 注意：GUI 保存时会重写整个文件，自定义注释会丢失（字段说明以本模板为准）。
#
# privacy_policy_accepted = true | false
#     隐私政策同意记录（默认 false）。缺失或 false 时，下一次启动先显示
#     隐私政策并要求明确同意，之后才读取来源日志、建立缓存、写诊断日志与
#     同步价格；不同意时应用不进入业务界面，可直接退出。
#     该项由程序在交互安装成功或应用内确认后写入 true，须明确同意两份文档。
#     删除本行或改为 false 会在下一次启动重新询问。本地文件不是防篡改的
#     法律证明：手工写成 true 同样会被接受为「用户已知情」。
#
# privacy_policy_revision = <整数>
#     同意记录对应的隐私政策修订号（与 accepted 同一次保存写入）。
#     只有精确等于程序当前修订号才视为同意；低于、高于（例如用户降级到
#     旧版）或缺失都会在下一次启动显示「政策已更新」并重新询问。
#     没有该行的旧同意视为修订 1（升级后同样触发重新询问）。
#
# user_agreement_accepted = true | false
#     用户许可协议（docs/terms.md）同意记录（默认 false）。与隐私政策
#     同意在同一次保存写入；只有隐私政策同意的旧记录不算已同意协议，
#     即使其隐私修订号更高也会在下一次启动重新询问。
#
# user_agreement_revision = <整数>
#     同意记录对应的用户许可协议修订号（与隐私政策共用同一修订号）。
#     与隐私政策修订号必须一致且都精确等于程序当前修订，否则重新询问。
#
# price_auto_sync = true | false
#     价格自动同步（默认开启，每 24h 检查一次；关闭后仅停止自动同步，仍可手动联网更新价格）。
#
# proxy_mode = "system" | "direct" | "manual"
#     价格同步默认跟随系统，优先使用对应的 HTTP_PROXY、HTTPS_PROXY 和 NO_PROXY。
#     直连和手动模式均忽略环境变量及系统代理。手动地址不支持账号或密码。
# proxy_address = "http://127.0.0.1:7897"
#     仅用于手动模式，协议可选 http、https 或 socks5，须包含主机和端口。
#
# close_action = "minimize" | "quit"
#     点击窗口关闭按钮的默认动作：minimize = 最小化到托盘；quit = 直接退出。
#     删除或注释此行 = 每次关闭弹窗询问（也可在设置页「关闭窗口时」修改）。
#
# timezone = "Asia/Shanghai" | "local" | 其它 IANA 时区名
#     统计与展示时区（设置页「通用」分区的下拉写的就是这里）。
#     local = 跟随本机时区；其余必须是 IANA 时区名（如 UTC、America/New_York）。
#     缺省/删除此行 = Asia/Shanghai。非法值会被设置页拒绝保存（不会写入本文件）；
#     手工写入的非法值在读取时回退默认值并提示。
#
# collect_interval_secs = 5 | 10 | 30 | 60 | 300 | 600
#     JSONL 自动读取间隔（秒；设置页显示为 5s、10s、30s、1m、5m、10m）。
#     后台线程按该间隔采集原生日志并写入用量历史库，确有新增或更新时通知界面；
#     间隔从上一轮采集结束开始计时，首轮延迟取该间隔与 30 秒中的较小者。
#     缺省/删除此行 = 300（5 分钟）。其它值会被设置页拒绝保存（不会写入本文件）；
#     手工写入的非法值在读取时回退 300 并记一条 warn（不阻断启动）。
#
# [sources.claude] / [sources.codex]
#     设置页显示各应用总开关。有旧自定义来源时，可对该应用「重置为默认」，
#     恢复自动发现并清除追加目录和排除项，保留总开关与已保存用量。
#     enabled = true | false    该来源总开关；停用后完全不采集（历史库不删数据）。
#     auto_discover = true | false
#         自动发现：当前用户的默认日志根与环境变量指定的根（CODEX_HOME、
#         CLAUDE_CONFIG_DIR 只在启动时读取，修改后需重启 TokenScope）。
#     excluded_auto_paths = ["D:/logs/claude/projects"]
#         旧配置或手工配置排除的自动候选目录。
#
#     [[sources.claude.additional_paths]]
#     path = "D:/history/claude/projects"    手动追加的日志根（绝对路径）。
#     enabled = true | false                 该追加项的启停。
#
#     注意：同一应用的目录互不相同且不嵌套（保存时校验）；旧版 v1 的 dir 字段
#     已在升级时迁移为一个追加项并开启 auto_discover——已启用来源的默认目录
#     用量也会一并纳入，统计总量可能增加（不是重复计量）；原已停用来源保持停用。
#
# [sources.antigravity_cli]
#     enabled = true | false    Antigravity CLI 的总开关（缺失 = 启用）。
#     auto_discover = true | false
#         自动候选只有 ~/.gemini/antigravity-cli，不读取桌面版、IDE 或 ACP。
#         旧配置或手工配置仍可指定 CLI 根或其 brain 目录。
#
# [sources.antigravity_ide]
#     enabled = true | false    Antigravity IDE 1.16.5 的总开关（缺项 = 关闭）。
#        关闭时不探测目录或安装。请在设置中单独授权，仅支持 Windows。
#     auto_discover = true | false
#         自动候选根为 ~/.gemini/antigravity，只读取其 conversations 下
#         兼容的旧版 .pb 会话；不读取 brain、录制或账号等其它文件。
#
# [sources.codebuddy_cli]
#     enabled = true | false    CodeBuddy CLI 的总开关（缺失 = 启用）。
#     auto_discover = true | false
#         自动候选为 ~/.codebuddy/projects 及绝对 CODEBUDDY_CONFIG_DIR 下的 projects。
#         主会话与对应 subagents 子目录均按各自的调用步骤统计。
#
# [sources.deepseek_harness]
#     enabled = true | false    DeepSeek Harness 用量总开关（缺失 = 启用）。
#     auto_discover = true     默认读取 ~/.dsh/sessions 和 DSH_HOME 下的 sessions。
#         手动目录指向 sessions 目录。仅读取 JSONL 与 Zstd 压缩的 JSONL。
#
# [sources.mimo]
#     enabled = true | false    Xiaomi MiMo 本地请求用量总开关（缺失 = 启用）。
#     auto_discover = true     默认库 ~/.local/share/mimocode/mimocode.db 及同目录通道库。
#         启动时另检查 MIMOCODE_HOME/data 或 XDG_DATA_HOME/mimocode 和 MIMOCODE_DB。
#         手动路径可指向数据库文件或包含 mimocode.db 的数据目录。
#
# [sources.zcode]
#     enabled = true | false    ZCode 请求账本总开关（缺失 = 启用）。
#     auto_discover = true | false
#         默认库 ~/.zcode/cli/db/db.sqlite。启动环境可用 ZCODE_SESSION_DB_PATH
#         追加一个绝对库文件路径，兼容旧名 ZCODE_SESSION_DB。手动目录按 ZCode 配置根解释。
#
# [sources.opencode]
#     enabled = true | false    OpenCode SQLite 用量总开关（缺失 = 启用）。
#     auto_discover = true | false
#         检查 ~/.local/share/opencode/opencode.db、XDG_DATA_HOME/opencode 下的
#         默认库和通道库，以及 OPENCODE_DB 指定的文件。额外路径可指定数据库文件。
#
# [sources.qoder] / [sources.qoder_cn]
#     enabled = true | false    Qoder / Qoder CN 会话用量总开关（缺失 = 启用）。
#     auto_discover = true | false
#         默认扫描 ~/.qoder/projects 与 ~/.qoder-cn/projects 下的 state.json
#         会话账本（仅配合本机只读恢复的运行期密钥解密用量段，不启动客户端）。
`
