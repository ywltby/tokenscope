//! RC10：原生生产验收的**隔离路径根**。
//!
//! 只有以 `--features acceptance` 构建时才识别进程级环境变量
//! `TOKENSCOPE_ACCEPTANCE_ROOT`；普通构建里本模块的所有查询都返回 `None`，
//! 路径解析行为与验收前完全一致（不引入任何环境变量后门）。
//!
//! 规则（计划 RC10）：
//! - 启动最早阶段解析并验证；缺失/非法一律**拒绝验收启动**，绝不回退真实
//!   HOME——回退会拿用户 1.2 GB 真实日志和 `~/.tokenscope` 当验收对象，既
//!   破坏隐私也会污染缓存；
//! - 隔离根覆盖**全部**落盘目标：TokenScope 数据目录（cache.db、settings.toml
//!   与迁移备份、双源价格快照、pricing-index、view-cache、日志）、两个来源根、
//!   窗口状态，以及壳侧的 WebView 用户数据目录；
//! - 一次解析、进程内冻结（`OnceLock`），因此不存在"运行中途换根"导致的
//!   半隔离状态；重复设置按当前值不变，测试通过子进程获得干净进程。

use std::path::PathBuf;

#[cfg(all(test, feature = "acceptance"))]
mod write_preflight_tests {
    use std::fs;
    use std::path::PathBuf;
    use std::process::Command;
    use std::time::SystemTime;

    const HARDLINK_ROOT: &str = "TOKENSCOPE_TEST_ACCEPTANCE_HARDLINK_ROOT";
    const SCENARIO: &str = "TOKENSCOPE_TEST_ACCEPTANCE_HARDLINK_SCENARIO";

    #[test]
    fn direct_trace_start_and_first_append_reject_external_hardlinks() {
        let sandbox = std::env::temp_dir().join(format!(
            "agy-accept-{}-{}",
            std::process::id(),
            SystemTime::now()
                .duration_since(SystemTime::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir(&sandbox).unwrap();
        for scenario in ["before-bootstrap", "before-append"] {
            let root = sandbox.join(scenario);
            fs::create_dir(&root).unwrap();
            let outside = sandbox.join(format!("{scenario}.jsonl"));
            fs::write(&outside, b"").unwrap();
            let target = root.join("acceptance-trace.jsonl");
            if scenario == "before-bootstrap" {
                fs::hard_link(&outside, &target).unwrap();
            }
            let output = Command::new(std::env::current_exe().unwrap())
                .args([
                    "--exact",
                    "acceptance::write_preflight_tests::child_direct_trace_hardlink",
                    "--ignored",
                    "--nocapture",
                ])
                .env(HARDLINK_ROOT, &root)
                .env(SCENARIO, scenario)
                .env_remove("TOKENSCOPE_ACCEPTANCE_PRICING_BASE")
                .env_remove("TOKENSCOPE_ACCEPTANCE_OPENER")
                .output()
                .unwrap();
            assert!(
                output.status.success(),
                "{scenario}: {}\n{}",
                String::from_utf8_lossy(&output.stdout),
                String::from_utf8_lossy(&output.stderr)
            );
            assert!(String::from_utf8_lossy(&output.stdout).contains("1 passed"));
            assert!(fs::read(&outside).unwrap().is_empty(), "{scenario}");
            assert!(fs::read(&target).unwrap().is_empty(), "{scenario}");
            if scenario == "before-bootstrap" {
                assert_eq!(fs::read_dir(&root).unwrap().count(), 1);
            }
        }
    }

    #[test]
    #[ignore = "由父用例独立启动"]
    fn child_direct_trace_hardlink() {
        let root = PathBuf::from(std::env::var(HARDLINK_ROOT).unwrap());
        let scenario = std::env::var(SCENARIO).unwrap();
        let result = super::bootstrap_with(Some(root.to_str().unwrap().to_owned()));
        if scenario == "before-bootstrap" {
            assert!(result.is_err(), "必须在首笔启动写盘前拒绝硬链接");
        } else {
            result.unwrap();
            fs::hard_link(
                root.parent().unwrap().join("before-append.jsonl"),
                root.join("acceptance-trace.jsonl"),
            )
            .unwrap();
            assert!(
                super::record("business_ready", serde_json::json!({})).is_err(),
                "第一次打开追踪文件时必须再次核对硬链接"
            );
        }
    }
}

#[cfg(feature = "acceptance")]
#[path = "acceptance_trace.rs"]
mod trace;

/// 普通构建借用原地址，既不读验收变量，也不启用追踪。
pub fn pricing_url(
    default: &'static str,
    endpoint: &'static str,
) -> anyhow::Result<std::borrow::Cow<'static, str>> {
    #[cfg(feature = "acceptance")]
    {
        let _ = default;
        trace::pricing_url(endpoint)
    }
    #[cfg(not(feature = "acceptance"))]
    {
        let _ = endpoint;
        Ok(std::borrow::Cow::Borrowed(default))
    }
}

pub fn record(event: &str, fields: serde_json::Value) -> anyhow::Result<()> {
    #[cfg(feature = "acceptance")]
    {
        trace::record(event, fields)
    }
    #[cfg(not(feature = "acceptance"))]
    {
        let _ = (event, fields);
        Ok(())
    }
}

pub fn record_path(
    event: &str,
    path: &std::path::Path,
    fields: serde_json::Value,
) -> anyhow::Result<()> {
    #[cfg(feature = "acceptance")]
    {
        trace::record_path(event, path, fields)
    }
    #[cfg(not(feature = "acceptance"))]
    {
        let _ = (event, path, fields);
        Ok(())
    }
}

pub fn consent_saved(path: &std::path::Path) -> anyhow::Result<()> {
    #[cfg(feature = "acceptance")]
    {
        trace::consent_saved(path)
    }
    #[cfg(not(feature = "acceptance"))]
    {
        let _ = path;
        Ok(())
    }
}

pub fn record_opener(path: &std::path::Path) -> anyhow::Result<bool> {
    #[cfg(feature = "acceptance")]
    {
        trace::record_opener(path)
    }
    #[cfg(not(feature = "acceptance"))]
    {
        let _ = path;
        Ok(false)
    }
}

/// 验收根环境变量名（仅 acceptance 构建读取）。
pub const ENV_ROOT: &str = "TOKENSCOPE_ACCEPTANCE_ROOT";

/// 隔离根（已解析并冻结）；普通构建恒为 `None`。
pub fn root() -> Option<PathBuf> {
    imp::root()
}

/// TokenScope 自有数据目录的覆盖值（`None` = 走默认 `~/.tokenscope`）。
pub fn data_dir_override() -> Option<PathBuf> {
    imp::root().map(|r| r.join("tokenscope"))
}

/// agent 来源根的覆盖值。验收模式下**不允许**回退到真实 `~/.claude`、
/// `~/.codex`：即使隔离目录不存在也照实报告"目录不存在"，不改读真实来源。
/// 目录名沿用隔离根既有布局（`sources/claude`、`sources/codex`，与
/// prepare-native-acceptance.ps1 的生成契约一致），不随 `as_str` 变化。
pub fn source_dir_override(kind: crate::model::AgentKind) -> Option<PathBuf> {
    imp::root().map(|r| {
        let name = match kind {
            crate::model::AgentKind::ClaudeCode => "claude",
            crate::model::AgentKind::Codex => "codex",
            // WB04 接入两版 WorkBuddy 的验收来源目录
            crate::model::AgentKind::WorkBuddy => "workbuddy",
            crate::model::AgentKind::WorkBuddyAi => "workbuddy-ai",
            crate::model::AgentKind::AntigravityCli => "antigravity-cli",
        };
        r.join("sources").join(name)
    })
}

/// 日志目录覆盖值（`None` = 由 data_dir 派生）。
pub fn logs_dir_override() -> Option<PathBuf> {
    data_dir_override().map(|d| d.join("logs"))
}

/// 启动最早阶段调用：解析并验证环境变量。返回 Err 时调用方必须拒绝启动。
pub fn bootstrap() -> Result<(), String> {
    imp::bootstrap_from_env()
}

/// 显式注入验收根（仅供 acceptance 构建的测试/子进程使用；不读环境变量）。
#[doc(hidden)]
pub fn bootstrap_with(value: Option<String>) -> Result<(), String> {
    imp::bootstrap_with(value)
}

/// 本进程是否已完成验收根解析（区分"未 bootstrap"与"普通构建"）。
#[doc(hidden)]
pub fn bootstrapped() -> bool {
    imp::bootstrapped()
}

/// PR2 F04：领队工作前的受控注入——只存在于验收构建，生产构建没有任何
/// 环境变量通道。用于原生 E2E 观察「慢轮次持续到真实完成」与「失败恢复」：
/// - `TOKENSCOPE_ACCEPTANCE_COLLECT_DELAY_MS=<毫秒>`：每轮领队工作前睡眠
///   该时长（模拟慢扫描；不改变真实工作量与结果）；
/// - `TOKENSCOPE_ACCEPTANCE_COLLECT_FAIL_ON_ROUND=<N>`：第 N 轮领队工作
///   返回错误（一次性；第 N 轮之前的轮次与之后的轮次都正常）。
pub fn before_leader_work() -> Result<(), String> {
    imp::before_leader_work()
}

#[cfg(not(feature = "acceptance"))]
mod imp {
    use std::path::PathBuf;

    /// 普通构建：完全没有这条通道，任何路径解析都保持原样。
    pub fn root() -> Option<PathBuf> {
        None
    }
    pub fn bootstrap_from_env() -> Result<(), String> {
        Ok(())
    }
    pub fn bootstrap_with(_value: Option<String>) -> Result<(), String> {
        Err("当前构建未启用 acceptance feature，不接受验收根注入".to_string())
    }
    pub fn bootstrapped() -> bool {
        false
    }
    pub fn before_leader_work() -> Result<(), String> {
        Ok(())
    }
}

#[cfg(feature = "acceptance")]
mod imp {
    use std::fs::{self, File, Metadata, OpenOptions};
    use std::io::ErrorKind;
    use std::path::{Path, PathBuf};
    use std::sync::OnceLock;

    use super::ENV_ROOT;

    /// 冻结的验收根：`None` 仍表示"已 bootstrap，但本进程不是验收实例"——
    /// 只有 bootstrap 成功才会写入，因此不会出现半解析状态。
    static ROOT: OnceLock<Option<PathBuf>> = OnceLock::new();
    static BOOTSTRAP_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

    pub fn root() -> Option<PathBuf> {
        ROOT.get().cloned().flatten()
    }

    pub fn bootstrapped() -> bool {
        ROOT.get().is_some()
    }

    /// 领队工作前的受控注入（仅验收构建）：每轮延迟 + 第 N 轮一次性失败。
    /// 环境变量在首次调用时读取（采集进程的启动环境固定，无中途换值需求）。
    pub fn before_leader_work() -> Result<(), String> {
        static ROUND: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);
        super::trace::record("collect_round_start", serde_json::json!({}))
            .map_err(|error| format!("{error:#}"))?;
        use std::sync::atomic::Ordering;
        static DELAY_MS: OnceLock<u64> = OnceLock::new();
        let delay_ms = *DELAY_MS.get_or_init(|| {
            std::env::var("TOKENSCOPE_ACCEPTANCE_COLLECT_DELAY_MS")
                .ok()
                .and_then(|v| v.trim().parse::<u64>().ok())
                .unwrap_or(0)
        });
        if delay_ms > 0 {
            std::thread::sleep(std::time::Duration::from_millis(delay_ms));
        }
        static FAIL_ROUND: OnceLock<Option<u64>> = OnceLock::new();
        let fail_round = *FAIL_ROUND.get_or_init(|| {
            std::env::var("TOKENSCOPE_ACCEPTANCE_COLLECT_FAIL_ON_ROUND")
                .ok()
                .and_then(|v| v.trim().parse::<u64>().ok())
        });
        let round = ROUND.fetch_add(1, Ordering::SeqCst) + 1;
        if fail_round == Some(round) {
            return Err(format!(
                "验收注入：第 {round} 轮采集失败（TOKENSCOPE_ACCEPTANCE_COLLECT_FAIL_ON_ROUND）"
            ));
        }
        Ok(())
    }

    pub fn bootstrap_from_env() -> Result<(), String> {
        bootstrap_with(std::env::var(ENV_ROOT).ok())
    }

    pub fn bootstrap_with(value: Option<String>) -> Result<(), String> {
        let _guard = BOOTSTRAP_LOCK
            .lock()
            .map_err(|_| "验收启动锁已损坏".to_string())?;
        let resolved = match value {
            Some(raw) => validate(&raw)?,
            // 显式允许"无验收根"的普通 acceptance 构建运行（例如只跑单测）：
            // 只有 shell 的 run() 把它当硬性前置，库侧这里保持可组合。
            None => None,
        };
        if let Some(prev) = ROOT.get() {
            // 已冻结：不一致的二次注入必须暴露，不能静默沿用旧值。
            return match (prev.as_ref(), resolved.as_ref()) {
                (a, b) if a == b => {
                    super::trace::bootstrap(resolved.as_deref()).map_err(|e| format!("{e:#}"))
                }
                _ => Err(format!(
                    "验收根已冻结为 {:?}，拒绝改为 {:?}",
                    prev.as_ref(),
                    resolved
                )),
            };
        }
        super::trace::bootstrap(resolved.as_deref()).map_err(|e| format!("{e:#}"))?;
        let _ = ROOT.set(resolved.clone());
        match resolved {
            Some(p) => {
                // 保证数据目录与来源根目录存在：缺失时由我们创建，而不是
                // 回退真实路径。
                std::fs::create_dir_all(p.join("tokenscope")).map_err(|e| {
                    format!(
                        "创建验收数据目录失败：{}（{e}）",
                        p.join("tokenscope").display()
                    )
                })?;
                log::info!("验收模式启动，隔离根 = {}", p.display());
                Ok(())
            }
            None => Ok(()),
        }
    }

    /// 去掉 Windows `\\?\` / `\\?\UNC\` 前缀：canonicalize 会加上它，而路径会
    /// 一路出现在 source_status、设置页与错误信息里（难看且部分外壳 API 不接受），
    /// 唯一性判断不受影响（两侧同样处理）。
    fn strip_verbatim(p: &Path) -> PathBuf {
        let s = p.to_string_lossy();
        if let Some(rest) = s.strip_prefix(r"\\?\UNC\") {
            return PathBuf::from(format!(r"\\{rest}"));
        }
        if let Some(rest) = s.strip_prefix(r"\\?\") {
            return PathBuf::from(rest);
        }
        p.to_path_buf()
    }

    // 不把权限错误或断链当成「该路径稍后会新建」。先取最长可读祖先，再把
    // 未存在的尾部拼回去，因此 .gemini 子目录尚不存在时也照样受保护。
    fn canonical_with_missing_tail(path: &Path) -> Result<PathBuf, String> {
        let mut current = path;
        let mut missing = Vec::new();
        loop {
            match fs::symlink_metadata(current) {
                Ok(_) => {
                    let real = current
                        .canonicalize()
                        .map_err(|e| format!("验收路径无法解析：{}（{e}）", current.display()))?;
                    let mut result = strip_verbatim(&real);
                    for part in missing.into_iter().rev() {
                        result.push(part);
                    }
                    return Ok(result);
                }
                Err(e) if e.kind() == ErrorKind::NotFound => {
                    missing.push(
                        current.file_name().ok_or_else(|| {
                            format!("验收路径没有可解析的祖先：{}", path.display())
                        })?,
                    );
                    current = current
                        .parent()
                        .ok_or_else(|| format!("验收路径没有可解析的祖先：{}", path.display()))?;
                }
                Err(e) => {
                    return Err(format!("验收路径无法检查：{}（{e}）", current.display()));
                }
            }
        }
    }

    fn within(path: &Path, root: &Path) -> bool {
        #[cfg(windows)]
        {
            PathBuf::from(path.to_string_lossy().to_lowercase())
                .starts_with(PathBuf::from(root.to_string_lossy().to_lowercase()))
        }
        #[cfg(not(windows))]
        path.starts_with(root)
    }

    fn is_link(metadata: &Metadata) -> bool {
        #[cfg(windows)]
        {
            use std::os::windows::fs::MetadataExt;
            metadata.file_attributes() & 0x400 != 0 // FILE_ATTRIBUTE_REPARSE_POINT
        }
        #[cfg(not(windows))]
        metadata.file_type().is_symlink()
    }

    pub(super) fn no_follow(options: &mut OpenOptions) -> &mut OpenOptions {
        #[cfg(windows)]
        {
            use std::os::windows::fs::OpenOptionsExt;
            options.custom_flags(0x0020_0000); // FILE_FLAG_OPEN_REPARSE_POINT
        }
        options
    }

    #[cfg(windows)]
    fn link_count(file: &File) -> std::io::Result<u32> {
        use std::os::windows::io::AsRawHandle;
        // FILETIME is two DWORDs. The layout is BY_HANDLE_FILE_INFORMATION
        // from fileapi.h, needed because std's Windows nlink accessor is unstable.
        #[repr(C)]
        struct FileInformation {
            attributes: u32,
            creation: [u32; 2],
            access: [u32; 2],
            write: [u32; 2],
            volume_serial: u32,
            size_high: u32,
            size_low: u32,
            links: u32,
            index_high: u32,
            index_low: u32,
        }
        #[link(name = "kernel32")]
        unsafe extern "system" {
            fn GetFileInformationByHandle(
                file: *mut std::ffi::c_void,
                information: *mut FileInformation,
            ) -> i32;
        }
        let mut info = std::mem::MaybeUninit::uninit();
        // The File owns the handle for the duration of this call, and the
        // Win32 API initializes the whole output structure on success.
        if unsafe { GetFileInformationByHandle(file.as_raw_handle(), info.as_mut_ptr()) } == 0 {
            return Err(std::io::Error::last_os_error());
        }
        Ok(unsafe { info.assume_init() }.links)
    }

    #[cfg(unix)]
    fn link_count(file: &File) -> std::io::Result<u64> {
        use std::os::unix::fs::MetadataExt;
        Ok(file.metadata()?.nlink())
    }

    #[cfg(not(any(windows, unix)))]
    fn link_count(_file: &File) -> std::io::Result<u32> {
        Err(std::io::Error::new(
            ErrorKind::Unsupported,
            "file link count unavailable",
        ))
    }

    pub(super) fn ensure_regular_single_link(file: &File) -> Result<(), String> {
        let metadata = file
            .metadata()
            .map_err(|e| format!("无法检查验收文件句柄：{e}"))?;
        if !metadata.is_file() || is_link(&metadata) {
            return Err("拒绝打开非普通文件或重解析点作为验收产物".to_string());
        }
        let links = link_count(file).map_err(|e| format!("无法取得验收文件链接数：{e}"))?;
        if links != 1 {
            return Err(format!("验收文件不是独立普通文件（nlink={links}）"));
        }
        Ok(())
    }

    fn check_entry(path: &Path, metadata: &Metadata) -> Result<(), String> {
        if is_link(metadata) {
            return Err(format!("验收根内禁止联接或重解析点：{}", path.display()));
        }
        if metadata.is_file() {
            let mut options = OpenOptions::new();
            options.read(true);
            #[cfg(windows)]
            {
                use std::os::windows::fs::OpenOptionsExt;
                // 属性句柄不要求读取内容，且能检查已被其他进程打开的文件。
                options.access_mode(0);
            }
            let file = no_follow(&mut options)
                .open(path)
                .map_err(|e| format!("无法检查验收文件 {}（{e}）", path.display()))?;
            ensure_regular_single_link(&file)?;
        } else if !metadata.is_dir() {
            return Err(format!("验收根内不是普通目录或文件：{}", path.display()));
        }
        Ok(())
    }

    fn reject_links_in_existing_tree(root: &Path) -> Result<(), String> {
        let mut pending = vec![root.to_path_buf()];
        while let Some(path) = pending.pop() {
            let metadata = fs::symlink_metadata(&path)
                .map_err(|e| format!("无法检查验收条目 {}（{e}）", path.display()))?;
            check_entry(&path, &metadata)?;
            if metadata.is_dir() {
                let children = fs::read_dir(&path)
                    .map_err(|e| format!("无法走查验收目录 {}（{e}）", path.display()))?;
                for child in children {
                    let child = child.map_err(|e| format!("无法走查验收条目（{e}）"))?;
                    pending.push(child.path());
                }
            }
        }
        Ok(())
    }

    fn check_write_target(root: &Path, path: &Path, directory: bool) -> Result<(), String> {
        let real = canonical_with_missing_tail(path)?;
        if !within(&real, root) {
            return Err(format!("拒绝写入隔离根外的验收路径：{}", path.display()));
        }
        match fs::symlink_metadata(path) {
            Ok(metadata) => {
                check_entry(path, &metadata)?;
                if metadata.is_dir() != directory {
                    return Err(format!("验收拟写路径类型不符：{}", path.display()));
                }
            }
            Err(e) if e.kind() == ErrorKind::NotFound => {}
            Err(e) => return Err(format!("无法检查验收拟写路径 {}（{e}）", path.display())),
        }
        Ok(())
    }

    pub(super) fn preflight_trace_path(root: &Path, path: &Path) -> Result<(), String> {
        check_write_target(root, path, false)
    }

    /// 验证真实根互不包含，并在 trace bootstrap 或目录创建前检查整个既有根。
    fn validate(raw: &str) -> Result<Option<PathBuf>, String> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Err(format!("{ENV_ROOT} 为空：验收构建需要隔离根绝对路径"));
        }
        let p = Path::new(trimmed);
        if !p.is_absolute() {
            return Err(format!("{ENV_ROOT} 必须是绝对路径，收到 {trimmed}"));
        }
        if !p.exists() {
            return Err(format!(
                "{ENV_ROOT} 指向的路径不存在：{trimmed}（先运行 scripts/prepare-native-acceptance.ps1）"
            ));
        }
        if !p.is_dir() {
            return Err(format!("{ENV_ROOT} 必须是目录：{trimmed}"));
        }
        let canon = p
            .canonicalize()
            .map_err(|e| format!("{ENV_ROOT} 解析失败：{trimmed}（{e}）"))?;
        let canon = strip_verbatim(&canon);
        let home = dirs::home_dir()
            .ok_or_else(|| "无法定位用户主目录，拒绝在未知环境下进入验收模式".to_string())?;
        let home_canon = canonical_with_missing_tail(&home)?;
        if within(&home_canon, &canon) {
            return Err(format!("{ENV_ROOT} 不得等于或包含真实用户主目录"));
        }
        for relative in [
            ".tokenscope",
            ".claude",
            ".codex",
            ".cc-switch",
            ".workbuddy",
            ".workbuddy-ai",
            ".gemini/antigravity-cli",
        ] {
            let protected = canonical_with_missing_tail(&home_canon.join(relative))?;
            if within(&protected, &canon) || within(&canon, &protected) {
                return Err(format!(
                    "{ENV_ROOT} 不得与真实用户数据目录互相包含（{relative} 与 {trimmed} 冲突）"
                ));
            }
        }
        reject_links_in_existing_tree(&canon)?;
        // 固定布局以及后续原子替换/迁移产物的父目录。动态文件名始终由
        // 已核对的目录派生，而已有的所有文件均已经过上面的完整走查。
        for relative in [
            "tokenscope",
            "tokenscope/logs",
            "sources",
            "sources/claude",
            "sources/codex",
            "sources/workbuddy",
            "sources/workbuddy-ai",
            "sources/antigravity-cli",
            "webview",
        ] {
            check_write_target(&canon, &canon.join(relative), true)?;
        }
        for relative in [
            "acceptance-trace.jsonl",
            "autostart-state.json",
            "tokenscope/settings.toml",
            "tokenscope/settings.json",
            "tokenscope/settings.json.bak",
            "tokenscope/history.db",
            "tokenscope/cache.db",
            "tokenscope/pricing.toml",
            "tokenscope/pricing-modelsdev.json",
            "tokenscope/pricing-openrouter.json",
            "tokenscope/pricing-index.json",
            "tokenscope/view-cache.json",
            "tokenscope/window-state.json",
        ] {
            check_write_target(&canon, &canon.join(relative), false)?;
        }
        Ok(Some(canon))
    }
}
