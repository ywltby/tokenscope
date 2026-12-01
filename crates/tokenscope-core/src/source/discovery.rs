//! PR3 S02：来源发现——把设置 + 启动环境解析为稳定排序的来源根集合。
//!
//! 职责边界（计划 §9.3）：
//! - **只做解析与探测**，不扫描用量、不打开历史库、不写任何文件；
//! - 固定候选 = 默认根 + 启动环境派生根 + 手动追加项；不枚举主目录、
//!   不提权、不做整盘搜索；
//! - 环境变量只来自 [`StartupEnv`] 快照（生产启动时捕获一次，每轮不得重读）；
//!   测试直接构造上下文，绝不读进程全局环境；
//! - 每轮重新规范化（不缓存根身份，§0 第 3 条）；同一规范化根合并 origin 标签；
//! - 行有效启用 = 应用总开关且至少一个 origin 启用；总开关不改写各行用户选择。

use std::path::{Path, PathBuf};
use std::sync::Arc;

use anyhow::Result;

use crate::model::AgentKind;
use crate::settings::{Settings, SourceConfig, normalized_key};

/// 探测分类（§9.3 第 8 条：缺失/无权限/普通文件/失效链接不合成"缺失"）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ProbeState {
    /// 存在且是目录。
    Ready,
    /// 不存在（默认根缺失可隐藏；环境/手动根保留行）。
    Missing,
    /// 存在但读取被拒（权限等）——显示"无权限"，不伪报缺失。
    NoPermission(String),
    /// 存在但不是可用目录：普通文件或失效链接（detail 说明形态）。
    NotADirectory(String),
}

/// 一次根探测：分类 + 身份解析（可访问时 canonicalize，覆盖联接/符号链接/
/// 8.3 短名/大小写；不可访问时 `canonical = None`，身份未确认）。
#[derive(Debug, Clone)]
pub struct RootProbe {
    pub state: ProbeState,
    pub canonical: Option<PathBuf>,
}

/// 探测器注入点：生产用文件系统实现；测试注入全部分类，绝不触真实盘。
pub type ProbeFn = Arc<dyn Fn(&Path) -> RootProbe + Send + Sync>;

/// 生产探测器：`symlink_metadata` 分类 + `canonicalize` 身份。
pub fn filesystem_probe() -> ProbeFn {
    Arc::new(|path: &Path| {
        let link = match std::fs::symlink_metadata(path) {
            Ok(md) => md,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                return RootProbe {
                    state: ProbeState::Missing,
                    canonical: None,
                };
            }
            Err(e) => {
                return RootProbe {
                    state: ProbeState::NoPermission(e.to_string()),
                    canonical: None,
                };
            }
        };
        match std::fs::metadata(path) {
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                if link.is_symlink() {
                    RootProbe {
                        state: ProbeState::NotADirectory("失效链接（目标不存在）".to_string()),
                        canonical: None,
                    }
                } else {
                    RootProbe {
                        state: ProbeState::Missing,
                        canonical: None,
                    }
                }
            }
            Err(e) => RootProbe {
                state: ProbeState::NoPermission(e.to_string()),
                canonical: None,
            },
            Ok(md) if !md.is_dir() => RootProbe {
                state: ProbeState::NotADirectory("路径存在但不是目录".to_string()),
                canonical: None,
            },
            Ok(_) => match path.canonicalize() {
                Ok(c) => RootProbe {
                    state: ProbeState::Ready,
                    canonical: Some(crate::report::strip_verbatim(c)),
                },
                Err(e) => RootProbe {
                    state: ProbeState::NoPermission(e.to_string()),
                    canonical: None,
                },
            },
        }
    })
}

/// 启动时捕获的环境快照（§2：只使用 TokenScope 启动时继承的值，修改后需重启）。
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct StartupEnv {
    pub codex_home: Option<String>,
    pub claude_config_dir: Option<String>,
    /// RC10/AC10：验收隔离上下文标志。环境候选根（`CODEX_HOME` /
    /// `CLAUDE_CONFIG_DIR`）直接来自启动环境、不受 acceptance 来源根重定向
    /// 约束，会把验收实例引向真实用户目录；该标志置位时两根一律不进入候选集。
    pub acceptance_isolated: bool,
}

/// 生产启动路径调用一次（S04 接线）；采集轮次禁止调用。
pub fn capture_startup_env() -> StartupEnv {
    StartupEnv {
        codex_home: std::env::var("CODEX_HOME").ok(),
        claude_config_dir: std::env::var("CLAUDE_CONFIG_DIR").ok(),
        // 生产上下文里 acceptance 构建一定先 bootstrap 了隔离根；普通构建为
        // false。测试注入的 StartupEnv 不经这里，需要时显式置位。
        acceptance_isolated: crate::acceptance::data_dir_override().is_some(),
    }
}

/// 来源候选的出处（决定启停控制、标签与映射绑定）。
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum OriginKind {
    /// 应用默认根。
    Default,
    /// 环境变量派生根（值 = 变量名）。
    Env(&'static str),
    /// 手动追加。
    Manual,
}

impl OriginKind {
    /// 标签（设置页"来源为默认自动/环境/手动多标签"用）。
    pub fn label(&self) -> &'static str {
        match self {
            OriginKind::Default => "默认自动",
            OriginKind::Env("CODEX_HOME") => "环境 CODEX_HOME",
            OriginKind::Env("CLAUDE_CONFIG_DIR") => "环境 CLAUDE_CONFIG_DIR",
            OriginKind::Env(_) => "环境",
            OriginKind::Manual => "手动",
        }
    }
    /// 稳定排序键：默认 < 环境 < 手动。
    fn order(&self) -> u8 {
        match self {
            OriginKind::Default => 0,
            OriginKind::Env(_) => 1,
            OriginKind::Manual => 2,
        }
    }
}

/// 一个 origin：该根从哪个候选来，带自己的配置路径与启用值。
#[derive(Debug, Clone)]
pub struct RootOrigin {
    pub kind: OriginKind,
    /// 配置路径（排除项匹配用稳定绝对配置路径；手动 = 追加项原样路径）。
    pub config_path: String,
    pub enabled: bool,
}

/// 解析后的一个来源根（同一规范化身份的 origin 已合并）。
#[derive(Debug, Clone)]
pub struct ResolvedRoot {
    pub agent: AgentKind,
    /// 显示路径（origin 稳定序里第一个的配置路径）。
    pub display_path: String,
    /// 规范化比较键（canonical 优先；不可访问用逻辑折叠）。
    pub identity_key: String,
    /// 身份是否已确认（canonicalize 成功；未确认时显示"身份未确认"诊断）。
    pub identity_confirmed: bool,
    pub state: ProbeState,
    pub origins: Vec<RootOrigin>,
    /// 项目映射绑定（仅 Claude；None = 禁用映射，诊断说明原因）。
    pub mapping_path: Option<PathBuf>,
    pub diagnostics: Vec<String>,
    /// 有效启停 = 应用总开关且至少一个 origin 启用。
    pub effective_enabled: bool,
    /// 跨应用根冲突（§4.1/§8.5）：与**另一应用**的有效根相同或互为父子时
    /// 双方都标记，值为对方的显示路径。被标记的行不进入本轮采集计划，
    /// 诊断写明对方——台账的"先遍历者获胜"会让后到应用空手而归，把对方
    /// 的日志交给自己的解析器，违反"两边都隔离"。
    pub conflict_with: Option<String>,
}

impl ResolvedRoot {
    /// 行 id（§9.3 第 5 条：不用数组下标；规范化身份键跨轮稳定）。
    pub fn id(&self) -> &str {
        &self.identity_key
    }
    /// 设置列表只隐藏纯默认的缺失行；停用的手动配置也是需要展示的记录。
    pub fn hidden_by_default_missing(&self) -> bool {
        matches!(self.state, ProbeState::Missing)
            && self.origins.iter().all(|o| o.kind == OriginKind::Default)
    }

    /// 采集与来源状态共用同一根过滤。缺失的手动根仍由采集报告诊断，
    /// 不可遍历的纯自动根只保留状态行；跨应用冲突的根不扫描。
    pub fn selected_for_collection(&self) -> bool {
        if !self.effective_enabled || self.conflict_with.is_some() {
            return false;
        }
        let has_enabled_manual = self
            .origins
            .iter()
            .any(|o| o.enabled && o.kind == OriginKind::Manual);
        has_enabled_manual
            || !matches!(
                self.state,
                ProbeState::Missing | ProbeState::NotADirectory(_)
            )
    }
}

/// 一次来源解析的结果。
#[derive(Debug, Clone)]
pub struct ResolvedSources {
    /// 稳定排序（agent、identity_key）。
    pub roots: Vec<ResolvedRoot>,
    /// 上下文签名：根集合、映射、启停与探测状态的稳定摘要（采集复用键用；
    /// 不含随机值/当前时间，热轮不因此失效）。
    pub signature: String,
}

pub fn resolve_source_settings(ctx: &DiscoveryContext, settings: &Settings) -> ResolvedSources {
    resolve_sources(
        ctx,
        &settings.source_config(AgentKind::ClaudeCode),
        &settings.source_config(AgentKind::Codex),
        &settings.source_config(AgentKind::WorkBuddy),
        &settings.source_config(AgentKind::WorkBuddyAi),
        &settings.source_config(AgentKind::AntigravityCli),
    )
}

/// 发现上下文：注入默认锚点、启动环境与探测器（§9.3 第 1、2 条）。
#[derive(Clone)]
pub struct DiscoveryContext {
    /// 默认 Claude 日志根。
    pub claude_default_root: PathBuf,
    /// 默认 Claude 项目映射（A03；acceptance 模式为隔离根下的 claude.json）。
    pub claude_default_mapping: PathBuf,
    /// 默认 Codex 双根（sessions + archived_sessions）。
    pub codex_default_roots: Vec<PathBuf>,
    /// WB04：两个 WorkBuddy 的默认根（`projects/`）。
    pub workbuddy_default_root: PathBuf,
    pub workbuddy_ai_default_root: PathBuf,
    pub antigravity_cli_default_root: PathBuf,
    /// RC10/AC10：验收隔离根（`env.acceptance_isolated` 置位时必填）。
    /// 旧格式显式目录与手动追加目录只允许落在此根内；`None` = 普通产品
    /// 模式，来源语义不受约束。
    pub acceptance_root: Option<PathBuf>,
    pub env: StartupEnv,
    pub probe: ProbeFn,
}

impl DiscoveryContext {
    /// 生产上下文：默认锚点与采集侧同源（acceptance 构建自动落到隔离根），
    /// 环境用启动快照——本函数不在采集轮次调用。
    pub fn production(env: StartupEnv) -> Result<Self> {
        if let Some(claude_src) = crate::acceptance::source_dir_override(AgentKind::ClaudeCode) {
            let codex_src = crate::acceptance::source_dir_override(AgentKind::Codex)
                .ok_or_else(|| anyhow::anyhow!("验收根缺少 codex 来源目录"))?;
            let wb_src = crate::acceptance::source_dir_override(AgentKind::WorkBuddy)
                .ok_or_else(|| anyhow::anyhow!("验收根缺少 workbuddy 来源目录"))?;
            let wba_src = crate::acceptance::source_dir_override(AgentKind::WorkBuddyAi)
                .ok_or_else(|| anyhow::anyhow!("验收根缺少 workbuddy-ai 来源目录"))?;
            let ag_src = crate::acceptance::source_dir_override(AgentKind::AntigravityCli)
                .ok_or_else(|| anyhow::anyhow!("验收根缺少 antigravity-cli 来源目录"))?;
            return Ok(Self {
                claude_default_root: claude_src.join("projects"),
                claude_default_mapping: claude_src.join("claude.json"),
                codex_default_roots: vec![
                    codex_src.join("sessions"),
                    codex_src.join("archived_sessions"),
                ],
                workbuddy_default_root: wb_src.join("projects"),
                workbuddy_ai_default_root: wba_src.join("projects"),
                antigravity_cli_default_root: ag_src,
                acceptance_root: Some(crate::acceptance::root().unwrap_or_else(|| {
                    claude_src
                        .parent()
                        .map(|p| p.to_path_buf())
                        .unwrap_or_else(|| claude_src.clone())
                })),
                env,
                probe: filesystem_probe(),
            });
        }
        let home = dirs::home_dir().ok_or_else(|| anyhow::anyhow!("无法定位用户主目录"))?;
        Ok(Self::for_test(home, env, filesystem_probe()))
    }

    /// 测试上下文：注入主目录（默认锚点由它派生），与真实布局一致。
    pub fn for_test(home: impl Into<PathBuf>, env: StartupEnv, probe: ProbeFn) -> Self {
        let home = home.into();
        Self {
            claude_default_root: home.join(".claude").join("projects"),
            claude_default_mapping: home.join(".claude.json"),
            codex_default_roots: vec![
                home.join(".codex").join("sessions"),
                home.join(".codex").join("archived_sessions"),
            ],
            workbuddy_default_root: home.join(".workbuddy").join("projects"),
            workbuddy_ai_default_root: home.join(".workbuddy-ai").join("projects"),
            antigravity_cli_default_root: home.join(".gemini").join("antigravity-cli"),
            acceptance_root: None,
            env,
            probe,
        }
    }

    fn env_candidate(&self, raw: Option<&String>) -> Option<(PathBuf, Vec<String>)> {
        let raw = raw?;
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Some((PathBuf::new(), vec![])); // 空串：调用方按"忽略"处理
        }
        let p = Path::new(trimmed);
        if !p.is_absolute() {
            return Some((
                PathBuf::new(),
                vec![format!(
                    "环境变量指向相对路径 {trimmed:?}，已忽略（环境变量必须是绝对路径；修改后需重启）"
                )],
            ));
        }
        Some((p.to_path_buf(), vec![]))
    }
}

/// 统一的 canonical 身份（canonicalize + 剥离 Windows `\?\` 前缀）；
/// 生产探测器与测试注入共用，保证行 id 形态一致。
pub fn canonical_identity(path: &Path) -> Option<PathBuf> {
    path.canonicalize().ok().map(crate::report::strip_verbatim)
}

/// 逻辑规范化键：组件折叠 + Windows 大小写折叠（与设置侧排除项匹配同一函数）。
fn logical_key(p: &Path) -> String {
    crate::settings::normalized_key(p)
}

struct Candidate {
    agent: AgentKind,
    kind: OriginKind,
    config_path: String,
    enabled: bool,
    probe: RootProbe,
    /// 已核实的映射绑定（默认 Claude 根 = A03 默认绑定；其余为 None）。
    mapping: Option<PathBuf>,
    /// 映射**明确禁用**（自定义/手动/环境根，A03）——区别于"未指定"，
    /// 不得被合并阶段的默认修复逻辑改成默认绑定。
    mapping_disabled: bool,
    diagnostics: Vec<String>,
}

/// 解析来源根集合（§2：每轮采集开始时调用并冻结结果）。
///
/// 未迁移旧格式（[`SourceConfig::is_legacy_dir_semantics`]）仍按旧语义：
/// 显式 dir 单根取代默认根（映射禁用），无 dir 时仅默认根，Codex 环境根
/// **替代**默认根——迁移失败窗口期不扩大读取范围；新格式为追加语义。
pub fn resolve_sources(
    ctx: &DiscoveryContext,
    claude: &SourceConfig,
    codex: &SourceConfig,
    workbuddy: &SourceConfig,
    workbuddy_ai: &SourceConfig,
    antigravity_cli: &SourceConfig,
) -> ResolvedSources {
    let mut candidates: Vec<Candidate> = Vec::new();
    // RC10/AC10（五轮复核）：验收隔离上下文里，用户可配置的路径（旧格式显式
    // 目录、手动追加目录）必须**真实落在验收根内**——按 canonicalize 解析后
    // 判定，覆盖 `..` 组件逃逸与 junction/symlink 别名；无法解析（断链、不
    // 存在、权限）即无法证明在根内，一律拒绝。普通产品模式（acceptance_root
    // = None 或未置隔离标志）不受约束，来源语义原样保留。判断先行：被拒绝
    // 的路径不做来源探测（probe 只在判定通过后执行）。
    let acceptance_root_canonical: Option<PathBuf> =
        match (&ctx.acceptance_root, ctx.env.acceptance_isolated) {
            // 隔离标志置位但根无法解析：无法证明任何路径在根内，fail closed
            (Some(root), true) => std::fs::canonicalize(root).ok(),
            // 八轮复核问题 2：隔离标志置位但根缺失（None）同样 fail closed——
            // 无法证明任何路径在根内，绝不回退为无限制模式。
            (None, true) => None,
            // 普通产品模式：不受约束
            _ => Some(PathBuf::new()),
        };
    let acceptance_constraint = |path: &Path| -> bool {
        match acceptance_root_canonical.as_ref() {
            // 普通模式（占位空根）：不受约束
            Some(root_canon) if root_canon.as_os_str().is_empty() => true,
            Some(root_canon) => match std::fs::canonicalize(path) {
                Ok(canon) => canon.starts_with(root_canon),
                // 无法解析（断链/不存在/权限）= 无法证明在根内 → 拒绝
                Err(_) => false,
            },
            // 隔离标志置位且根不可解析：全部拒绝
            None => false,
        }
    };
    // 被拒的默认/回退路径不探测、不启用：生成 Missing 占位（诊断挂行上）。
    // 隔离标志置位但根缺失/无法证明时，约束恒 false → 全部候选停用，绝不回退
    // 为无限制模式。
    let not_probed = RootProbe {
        state: ProbeState::Missing,
        canonical: None,
    };
    let acceptance_default_diag = |path: &Path| -> (bool, Vec<String>) {
        if acceptance_constraint(path) {
            (true, vec![])
        } else {
            (
                false,
                vec![format!(
                    "验收隔离模式：路径 {} 的真实位置不在验收根内（含 .. 别名/链接别名/无法解析），已停用——不把隔离根之外的目录当作来源",
                    path.display()
                )],
            )
        }
    };
    let acceptance_dropped_diag = |path: &Path| -> Vec<String> {
        if acceptance_constraint(path) {
            vec![]
        } else {
            vec![format!(
                "验收隔离模式：路径 {} 的真实位置不在验收根内（含 .. 别名/链接别名/无法解析），已忽略——不把隔离根之外的目录当作来源",
                path.display()
            )]
        }
    };
    // ── Claude ──
    if claude.is_legacy_dir_semantics() {
        let explicit = claude
            .dir
            .as_deref()
            .filter(|d| !d.trim().is_empty())
            .map(PathBuf::from);
        // 显式目录在隔离根之外 → 丢弃该候选（诊断挂在已生成的行上）；
        // 回退的默认根同样必须满足约束（隔离根内）——探测前判定。
        let explicit_dropped = explicit
            .as_ref()
            .map(|p| !acceptance_constraint(p))
            .unwrap_or(false);
        let root = match (&explicit, explicit_dropped) {
            (Some(p), false) => p.clone(),
            _ => ctx.claude_default_root.clone(),
        };
        let (root_allowed, root_diag) = acceptance_default_diag(&root);
        let mapping = if claude.dir.is_some() && !explicit_dropped {
            None // A03：自定义根不读取默认账户映射
        } else {
            Some(ctx.claude_default_mapping.clone())
        };
        let mut diagnostics = vec!["旧格式配置尚未迁移：仍按 v1 语义解析根".to_string()];
        if let Some(p) = &explicit {
            diagnostics.extend(acceptance_dropped_diag(p));
        }
        diagnostics.extend(root_diag);
        candidates.push(Candidate {
            agent: AgentKind::ClaudeCode,
            kind: OriginKind::Default,
            config_path: root.display().to_string(),
            enabled: root_allowed,
            probe: if root_allowed {
                (ctx.probe)(&root)
            } else {
                not_probed.clone()
            },
            mapping,
            mapping_disabled: claude.dir.is_some() && !explicit_dropped,
            diagnostics,
        });
    } else {
        let mut claude_default_diag = Vec::new();
        let acceptance_isolated = ctx.env.acceptance_isolated;
        if let Some((root, mut env_diag)) = ctx.env_candidate(ctx.env.claude_config_dir.as_ref()) {
            if acceptance_isolated {
                // 验收隔离上下文：环境根指向真实用户目录且不受 acceptance
                // 重定向约束，一律不进入候选集，只留"已忽略"诊断。
                env_diag.push(
                    "验收隔离模式：环境变量 CLAUDE_CONFIG_DIR 已忽略（不把隔离根之外的目录当作来源）"
                        .to_string(),
                );
            } else if root.as_os_str().is_empty() {
                env_diag.push("环境变量 CLAUDE_CONFIG_DIR 为空串，已忽略".to_string());
            } else {
                let env_root = root.join("projects");
                candidates.push(Candidate {
                    agent: AgentKind::ClaudeCode,
                    kind: OriginKind::Env("CLAUDE_CONFIG_DIR"),
                    config_path: env_root.display().to_string(),
                    enabled: claude.auto_discover && !excluded(claude, &env_root),
                    probe: (ctx.probe)(&env_root),
                    // 映射位置未核实 → 明确降级：禁用映射（§2 结论），不借用默认绑定
                    mapping: None,
                    mapping_disabled: true,
                    diagnostics: vec![],
                });
            }
            claude_default_diag.append(&mut env_diag);
        }
        let (claude_default_allowed, claude_default_stop) =
            acceptance_default_diag(&ctx.claude_default_root);
        let mut claude_default_diag_all = claude_default_diag;
        claude_default_diag_all.extend(claude_default_stop);
        candidates.push(Candidate {
            agent: AgentKind::ClaudeCode,
            kind: OriginKind::Default,
            config_path: ctx.claude_default_root.display().to_string(),
            enabled: claude_default_allowed
                && claude.auto_discover
                && !excluded(claude, &ctx.claude_default_root),
            probe: if claude_default_allowed {
                (ctx.probe)(&ctx.claude_default_root)
            } else {
                not_probed.clone()
            },
            mapping: Some(ctx.claude_default_mapping.clone()),
            mapping_disabled: false,
            diagnostics: claude_default_diag_all,
        });
        for entry in &claude.additional_paths {
            let root = PathBuf::from(&entry.path);
            if !acceptance_constraint(&root) {
                // RC10/AC10：隔离根之外的手动追加目录不进候选集；诊断挂在
                // 默认行上（没有可挂的独立行）。
                for c in candidates
                    .iter_mut()
                    .filter(|c| c.agent == AgentKind::ClaudeCode && c.kind == OriginKind::Default)
                {
                    c.diagnostics.extend(acceptance_dropped_diag(&root));
                }
                continue;
            }
            candidates.push(Candidate {
                agent: AgentKind::ClaudeCode,
                kind: OriginKind::Manual,
                config_path: entry.path.clone(),
                enabled: entry.enabled,
                probe: (ctx.probe)(&root),
                mapping: None, // 手动根不猜映射（A03）
                mapping_disabled: true,
                diagnostics: vec![],
            });
        }
    }
    // ── Codex ──
    if codex.is_legacy_dir_semantics() {
        let explicit = codex
            .dir
            .as_deref()
            .filter(|d| !d.trim().is_empty())
            .map(PathBuf::from);
        // RC10/AC10：验收隔离上下文里"环境根替代默认根"的旧语义同样被阻断——
        // CODEX_HOME 来自启动环境、不受 acceptance 来源根重定向约束。
        let acceptance_isolated = ctx.env.acceptance_isolated;
        let env_replacement = match ctx.env_candidate(ctx.env.codex_home.as_ref()) {
            // 旧语义：CODEX_HOME 替代默认 .codex
            Some((root, _)) if !root.as_os_str().is_empty() && !acceptance_isolated => {
                Some(vec![root.join("sessions"), root.join("archived_sessions")])
            }
            _ => None,
        };
        // RC10/AC10：显式目录在隔离根之外 → 丢弃该候选（回退默认/环境语义，
        // 诊断如实记录被丢弃的路径）。
        let explicit_dropped = explicit
            .as_ref()
            .map(|p| !acceptance_constraint(p))
            .unwrap_or(false);
        let (roots, origin) = match (&explicit, explicit_dropped, env_replacement) {
            (Some(d), false, _) => (vec![d.clone()], OriginKind::Default),
            (_, _, Some(roots)) => (roots, OriginKind::Env("CODEX_HOME")),
            _ => (ctx.codex_default_roots.clone(), OriginKind::Default),
        };
        let mut legacy_diag = vec!["旧格式配置尚未迁移：仍按 v1 语义解析根".to_string()];
        if let Some(p) = &explicit {
            legacy_diag.extend(acceptance_dropped_diag(p));
        }
        if acceptance_isolated && explicit.as_ref().is_none_or(|p| !acceptance_constraint(p)) {
            legacy_diag.push(
                "验收隔离模式：环境变量 CODEX_HOME 已忽略（不把隔离根之外的目录当作来源）"
                    .to_string(),
            );
        }
        for root in roots {
            // 回退的默认/环境双根同样必须满足约束（隔离根内）——探测前判定。
            let (allowed, stop) = acceptance_default_diag(&root);
            let mut row_diag = legacy_diag.clone();
            row_diag.extend(stop);
            candidates.push(Candidate {
                agent: AgentKind::Codex,
                kind: origin.clone(),
                config_path: root.display().to_string(),
                enabled: allowed,
                probe: if allowed {
                    (ctx.probe)(&root)
                } else {
                    not_probed.clone()
                },
                mapping: None,
                mapping_disabled: false,
                diagnostics: row_diag,
            });
        }
    } else {
        let mut codex_default_diag = Vec::new();
        let acceptance_isolated = ctx.env.acceptance_isolated;
        if let Some((base, mut env_diag)) = ctx.env_candidate(ctx.env.codex_home.as_ref()) {
            if acceptance_isolated {
                env_diag.push(
                    "验收隔离模式：环境变量 CODEX_HOME 已忽略（不把隔离根之外的目录当作来源）"
                        .to_string(),
                );
            } else if base.as_os_str().is_empty() {
                env_diag.push("环境变量 CODEX_HOME 为空串，已忽略".to_string());
            } else {
                for root in [base.join("sessions"), base.join("archived_sessions")] {
                    candidates.push(Candidate {
                        agent: AgentKind::Codex,
                        kind: OriginKind::Env("CODEX_HOME"),
                        config_path: root.display().to_string(),
                        enabled: codex.auto_discover && !excluded(codex, &root),
                        probe: (ctx.probe)(&root),
                        mapping: None,
                        mapping_disabled: true,
                        diagnostics: vec![],
                    });
                }
            }
            codex_default_diag.append(&mut env_diag);
        }
        for root in &ctx.codex_default_roots {
            let (allowed, stop) = acceptance_default_diag(root);
            let mut row_diag = codex_default_diag.clone();
            row_diag.extend(stop);
            candidates.push(Candidate {
                agent: AgentKind::Codex,
                kind: OriginKind::Default,
                config_path: root.display().to_string(),
                enabled: allowed && codex.auto_discover && !excluded(codex, root),
                probe: if allowed {
                    (ctx.probe)(root)
                } else {
                    not_probed.clone()
                },
                mapping: None,
                mapping_disabled: false,
                diagnostics: row_diag,
            });
        }
        for entry in &codex.additional_paths {
            let root = PathBuf::from(&entry.path);
            if !acceptance_constraint(&root) {
                for c in candidates
                    .iter_mut()
                    .filter(|c| c.agent == AgentKind::Codex && c.kind == OriginKind::Default)
                {
                    c.diagnostics.extend(acceptance_dropped_diag(&root));
                }
                continue;
            }
            candidates.push(Candidate {
                agent: AgentKind::Codex,
                kind: OriginKind::Manual,
                config_path: entry.path.clone(),
                enabled: entry.enabled,
                probe: (ctx.probe)(&root),
                mapping: None,
                mapping_disabled: true,
                diagnostics: vec![],
            });
        }
    }
    // ── WorkBuddy（WB04）：无环境变量派生根，候选 = 默认根 + 手动追加 ──
    for (kind, cfg, default_root) in [
        (AgentKind::WorkBuddy, workbuddy, &ctx.workbuddy_default_root),
        (
            AgentKind::WorkBuddyAi,
            workbuddy_ai,
            &ctx.workbuddy_ai_default_root,
        ),
        (
            AgentKind::AntigravityCli,
            antigravity_cli,
            &ctx.antigravity_cli_default_root,
        ),
    ] {
        let (allowed, stop) = acceptance_default_diag(default_root);
        candidates.push(Candidate {
            agent: kind,
            kind: OriginKind::Default,
            config_path: default_root.display().to_string(),
            enabled: allowed && cfg.auto_discover && !excluded(cfg, default_root),
            probe: if allowed {
                (ctx.probe)(default_root)
            } else {
                not_probed.clone()
            },
            mapping: None,
            mapping_disabled: false,
            diagnostics: stop,
        });
        for entry in &cfg.additional_paths {
            let root = PathBuf::from(&entry.path);
            if !acceptance_constraint(&root) {
                for c in candidates
                    .iter_mut()
                    .filter(|c| c.agent == kind && c.kind == OriginKind::Default)
                {
                    c.diagnostics.extend(acceptance_dropped_diag(&root));
                }
                continue;
            }
            candidates.push(Candidate {
                agent: kind,
                kind: OriginKind::Manual,
                config_path: entry.path.clone(),
                enabled: entry.enabled,
                probe: (ctx.probe)(&root),
                mapping: None,
                mapping_disabled: true,
                diagnostics: vec![],
            });
        }
    }
    let mut resolved = merge_candidates(candidates);
    // 行有效启用 = 应用总开关且至少一个 origin 启用（§9.3 第 3 条）；
    // 总开关只作用于有效值，不改写各行用户选择（重新开启时恢复原选择）。
    for row in &mut resolved.roots {
        let app_enabled = match row.agent {
            AgentKind::ClaudeCode => claude.enabled,
            AgentKind::Codex => codex.enabled,
            AgentKind::WorkBuddy => workbuddy.enabled,
            AgentKind::WorkBuddyAi => workbuddy_ai.enabled,
            AgentKind::AntigravityCli => antigravity_cli.enabled,
        };
        row.effective_enabled = row.effective_enabled && app_enabled;
    }
    mark_cross_app_conflicts(&mut resolved.roots);
    mark_same_app_overlap(&mut resolved.roots);
    resolved
}

/// 路径分量边界的父子关系（`a == b` 或一方在另一方之下）。输入是同一
/// 规范化函数（`normalized_key`：canonical 优先 + 小写 + 本地分隔符）产出
/// 的比较键；尾部分隔符在比较前去掉。
fn roots_nest_or_equal(a: &str, b: &str) -> bool {
    let a = a.trim_end_matches(['/', '\\']);
    let b = b.trim_end_matches(['/', '\\']);
    if a.is_empty() || b.is_empty() {
        return false;
    }
    if a == b {
        return true;
    }
    let (long, short) = if a.len() >= b.len() { (a, b) } else { (b, a) };
    long.get(..short.len()) == Some(short) && long[short.len()..].starts_with(['/', '\\'])
}

/// §4.1/§8.5：跨应用根冲突在**发现层整组隔离**——不同应用的两个有效根
/// 相同或互为父子时，双方都标记冲突并加诊断，不进入本轮读取。集中在这里
/// 判定是唯一能同时看到双侧根的位置：交给采集层按遍历顺序处理会变成
/// "先到者获胜"（后到应用被台账挡下空手而归，它的文件由先到应用的
/// 解析器读取），违反"两边都隔离、无先扫描者得"。
fn mark_cross_app_conflicts(roots: &mut [ResolvedRoot]) {
    let keys: Vec<String> = roots
        .iter()
        .map(|r| normalized_key(Path::new(&r.identity_key)))
        .collect();
    for i in 0..roots.len() {
        for j in (i + 1)..roots.len() {
            if roots[i].agent == roots[j].agent
                || !roots[i].effective_enabled
                || !roots[j].effective_enabled
            {
                continue;
            }
            if !roots_nest_or_equal(&keys[i], &keys[j]) {
                continue;
            }
            for (idx, peer_idx) in [(i, j), (j, i)] {
                let peer_path = roots[peer_idx].display_path.clone();
                let peer_agent = roots[peer_idx].agent.as_str();
                if roots[idx].conflict_with.is_none() {
                    roots[idx].conflict_with = Some(peer_path.clone());
                }
                let msg = format!(
                    "与 {} 的 {} 冲突（相同或互为父子）：本轮双方都不读取",
                    peer_agent, peer_path,
                );
                if !roots[idx].diagnostics.contains(&msg) {
                    roots[idx].diagnostics.push(msg);
                }
            }
        }
    }
}

/// §4.1：同应用嵌套属合法重叠——较小（父）根认领文件，子根行加"与 X 重叠"
/// 诊断说明读取去向（数据不丢、不重复计数；迁移提示已建议移除重叠手动行）。
fn mark_same_app_overlap(roots: &mut [ResolvedRoot]) {
    let keys: Vec<String> = roots
        .iter()
        .map(|r| normalized_key(Path::new(&r.identity_key)))
        .collect();
    for i in 0..roots.len() {
        for j in 0..roots.len() {
            if i == j
                || roots[i].agent != roots[j].agent
                || !roots[i].effective_enabled
                || !roots[j].effective_enabled
            {
                continue;
            }
            // i 是子根（更长且在 j 之下）：i 的文件由父根 j 认领读取。
            if keys[i].len() > keys[j].len() && roots_nest_or_equal(&keys[i], &keys[j]) {
                let msg = format!(
                    "与 {} 重叠，文件由 {} 读取",
                    roots[j].display_path, roots[j].display_path
                );
                if !roots[i].diagnostics.contains(&msg) {
                    roots[i].diagnostics.push(msg);
                }
            }
        }
    }
}

fn excluded(cfg: &SourceConfig, path: &Path) -> bool {
    let key = logical_key(path);
    cfg.excluded_auto_paths
        .iter()
        .any(|p| logical_key(Path::new(p)) == key)
}

/// 合并已核实绑定：任一候选给出默认绑定即保留（§2：冲突不猜测、优先已核实）。
fn merge_verified(a: Option<PathBuf>, b: Option<PathBuf>) -> Option<PathBuf> {
    a.or(b)
}

/// 同一规范化根合并 origin 标签；绑定已核实默认映射；产出诊断与稳定签名。
fn merge_candidates(candidates: Vec<Candidate>) -> ResolvedSources {
    let mut merged: Vec<ResolvedRoot> = Vec::new();
    let mut verified: Vec<Option<PathBuf>> = Vec::new();
    let mut disabled: Vec<bool> = Vec::new();
    for candidate in candidates {
        let identity = candidate
            .probe
            .canonical
            .clone()
            .map(|c| c.display().to_string())
            .unwrap_or_else(|| logical_key(Path::new(&candidate.config_path)));
        let confirmed = candidate.probe.canonical.is_some();
        if let Some(idx) = merged
            .iter()
            .position(|r| r.agent == candidate.agent && r.identity_key == identity)
        {
            // 同根：合并标签，保留已核实的默认绑定（§2：冲突不猜测）
            if candidate.mapping.is_some() && merged[idx].mapping_path.is_none() {
                merged[idx].mapping_path = candidate.mapping.clone();
            }
            verified[idx] = merge_verified(verified[idx].clone(), candidate.mapping.clone());
            disabled[idx] |= candidate.mapping_disabled;
            merged[idx].origins.push(RootOrigin {
                kind: candidate.kind,
                config_path: candidate.config_path,
                enabled: candidate.enabled,
            });
            merged[idx].diagnostics.extend(candidate.diagnostics);
            if merged[idx].state != candidate.probe.state {
                // 同一物理根两次探测结论不一致（不应发生）：记录，不猜测
                let prev = merged[idx].state.clone();
                merged[idx].diagnostics.push(format!(
                    "同一根在不同候选下探测状态不同：{:?} / {:?}",
                    prev, candidate.probe.state
                ));
            }
        } else {
            merged.push(ResolvedRoot {
                agent: candidate.agent,
                display_path: candidate.config_path.clone(),
                identity_key: identity,
                identity_confirmed: confirmed,
                state: candidate.probe.state,
                origins: vec![RootOrigin {
                    kind: candidate.kind,
                    config_path: candidate.config_path,
                    enabled: candidate.enabled,
                }],
                mapping_path: candidate.mapping.clone(),
                diagnostics: candidate.diagnostics,
                effective_enabled: false,
                conflict_with: None,
            });
            verified.push(candidate.mapping.clone());
            disabled.push(candidate.mapping_disabled);
        }
    }
    for (idx, row) in merged.iter_mut().enumerate() {
        row.origins.sort_by(|a, b| {
            a.kind
                .order()
                .cmp(&b.kind.order())
                .then_with(|| a.config_path.cmp(&b.config_path))
        });
        row.effective_enabled = row.origins.iter().any(|o| o.enabled);
        if !row.identity_confirmed {
            row.diagnostics
                .push("身份未确认：目录不可访问，仅按逻辑路径比较".to_string());
        }
        if row.agent == AgentKind::ClaudeCode {
            // 映射裁决：已核实绑定优先（默认根/legacy 无 dir）；明确禁用（A03：
            // 自定义/手动/环境根）不得被默认修复改成默认绑定
            if let Some(path) = &verified[idx] {
                row.mapping_path = Some(path.clone());
                if row.origins.len() > 1 {
                    row.diagnostics
                        .push("同一物理根由多个候选指到：项目映射采用已核实的默认绑定".to_string());
                }
            } else if disabled[idx] && row.mapping_path.is_none() {
                let env_root = row
                    .origins
                    .iter()
                    .any(|o| o.kind == OriginKind::Env("CLAUDE_CONFIG_DIR"));
                row.diagnostics.push(if env_root {
                    "CLAUDE_CONFIG_DIR 根的项目映射位置未核实，已禁用映射（不借用默认映射）"
                        .to_string()
                } else {
                    "该根为手动追加目录，项目映射已禁用（沿用 A03）".to_string()
                });
            } else if row.mapping_path.is_none() {
                // 未指定（理论不可达）：保守禁用，不猜
                row.diagnostics
                    .push("项目映射绑定未指定，已禁用".to_string());
            }
        }
    }
    merged.sort_by(|a, b| {
        a.agent
            .as_str()
            .cmp(b.agent.as_str())
            .then_with(|| a.identity_key.cmp(&b.identity_key))
    });
    let signature = context_signature(&merged);
    ResolvedSources {
        roots: merged,
        signature,
    }
}

/// FNV-1a 64：无依赖、跨轮稳定的上下文签名。
fn fnv1a(bytes: &[u8]) -> u64 {
    let mut hash: u64 = 0xcbf29ce484222325;
    for b in bytes {
        hash ^= u64::from(*b);
        hash = hash.wrapping_mul(0x100000001b3);
    }
    hash
}

fn context_signature(roots: &[ResolvedRoot]) -> String {
    let mut material = String::new();
    for row in roots {
        material.push_str(&format!(
            "{}|{}|{}|{:?}|map={}|origins={};",
            row.agent.as_str(),
            row.identity_key,
            row.effective_enabled,
            row.state,
            row.mapping_path
                .as_ref()
                .map(|p| p.display().to_string())
                .unwrap_or_default(),
            row.origins
                .iter()
                .map(|o| format!("{:?}={}={}", o.kind, o.config_path, o.enabled))
                .collect::<Vec<_>>()
                .join(","),
        ));
    }
    format!("{:016x}", fnv1a(material.as_bytes()))
}

// ── 行操作（§9.3 第 4、5 条）：启停作用于该行全部 origin ─────────────

/// 目标行的配置路径集合（调用方从解析行提取；配置字符串与落盘逐字对应，
/// 避免 canonical 身份与逻辑键两种形态之间的字符串匹配错位）。
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct RowConfigPaths {
    /// 该行自动 origin（默认/环境）的配置路径。
    pub auto: Vec<String>,
    /// 该行手动 origin 的配置路径。
    pub manual: Vec<String>,
}

/// 行启停：禁用 = 自动 origin 的配置路径加入排除项 + 该行手动项
/// enabled=false；开启 = 逆操作。总开关（`SourceConfig::enabled`）不在此
/// 改写。两个集合都为空 → 明确错误（调用方应先用 `row_exists` 定位行）。
pub fn set_row_enabled(
    cfg: &mut SourceConfig,
    paths: &RowConfigPaths,
    enabled: bool,
) -> Result<(), String> {
    let mut manual_touched = false;
    for entry in &mut cfg.additional_paths {
        if paths.manual.contains(&entry.path) {
            entry.enabled = enabled;
            manual_touched = true;
        }
    }
    if enabled {
        let row_keys: Vec<String> = paths
            .auto
            .iter()
            .map(|p| logical_key(Path::new(p)))
            .collect();
        cfg.excluded_auto_paths
            .retain(|p| !row_keys.contains(&logical_key(Path::new(p))));
    } else {
        for path in &paths.auto {
            if !cfg
                .excluded_auto_paths
                .iter()
                .any(|p| logical_key(Path::new(p)) == logical_key(Path::new(path)))
            {
                cfg.excluded_auto_paths.push(path.clone());
            }
        }
    }
    if paths.auto.is_empty() && !manual_touched {
        return Err("该行没有可操作的配置项（来源可能已变化，请重试）".to_string());
    }
    Ok(())
}

/// 移除仅删除该行手动项；自动标签保持原启停（§9.3 第 4 条）。
/// 行内没有手动 origin → 明确错误。
pub fn remove_manual_from_row(
    cfg: &mut SourceConfig,
    paths: &RowConfigPaths,
) -> Result<(), String> {
    let before = cfg.additional_paths.len();
    cfg.additional_paths
        .retain(|e| !paths.manual.contains(&e.path));
    if cfg.additional_paths.len() < before {
        return Ok(());
    }
    // 该行没有手动 origin（纯自动行）→ 不可移除
    Err("该行没有可移除的手动目录".to_string())
}

/// 供写接口按 id 定位行是否仍然存在（不存在 → 提示"来源已变化，请重试"）。
pub fn row_exists(roots: &[ResolvedRoot], agent: AgentKind, id: &str) -> bool {
    roots
        .iter()
        .any(|r| r.agent == agent && r.identity_key == id)
}
