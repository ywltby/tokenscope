# 外部 SQLite 统一只读抽象层（冷库零触碰 + 活跃 WAL 只读回退）实施计划

- **状态**：已实现并通过本地定向普通与 `--race` 验证（`feat/deepseek-harness`，待发版合入前补做运行中 ZCode 实机复核与版本递增）
- **核心目标**：在 `internal/core/sqliteengine` 中建立统一的外部只读 SQLite 访问抽象，解决 Windows 上外部程序运行持写句柄时 ZCode、CCS 手动导入、Antigravity CLI（及后续 SQLite 类来源）因 `FILE_SHARE_READ` 排写而触发 `ErrSharingViolation` 的共性问题，避免在各适配器重复实现活库回退逻辑。

## 1. 技术选型与背景

核对仓库锁定的 `github.com/ncruces/go-sqlite3@v0.38.2` 源码后，`vfs.SharedMemory` 的方法（`shmMap`/`shmLock`/`shmUnmap`/`shmBarrier`）均为包私有，外部无法实现自定义只读 `SharedMemory`；内置 `vfs.NewSharedMemory` 打开 `-shm` 时会先尝试 `os.O_RDWR | os.O_CREATE`，并在写者退出瞬间可能触发 `Truncate(0)` 或 `os.Remove`，不符合绝对只读要求。

因此采用**纯 Go Win32 严格只读 WAL 钉住协议 + 复用现有 `pageView` (`readervfs`)** 的统一引擎设计，不直接对源路径开 `ncruces/go-sqlite3` 连接，也不 fork 依赖：

- **阶段 1（冷库零触碰主路径）**：沿用 `withFrozenSnapshotFiles`（`FILE_SHARE_READ`），无写者持句柄时绝不打开或创建 `-shm`。
- **阶段 2（活跃 WAL 严格只读回退）**：仅当 `AllowLiveWAL: true` 且阶段 1 返回 `ErrSharingViolation` 时触发。所有 Win32 句柄仅请求 `GENERIC_READ` + `OPEN_EXISTING` + `FILE_SHARE_READ | FILE_SHARE_WRITE`，以非阻塞 4 个共享字节锁钉住一致快照后，由同一底层同时服务 `WithProtectedSnapshot`（大库按页读）与 `FreezeReadOnly`（有界内存拷贝后即刻释锁并保留 `Key()`/`Digest()` 缓存）。

## 2. 必须守住的不变量

1. **冷库零触碰**：无写者持句柄时走阶段 1，不打开/不创建 `-shm`，不改变源文件清单、内容与修改时间。
2. **OS 级零写入**：阶段 2 对 `db`、`-wal`、`-shm` 只允许 `GENERIC_READ` + `OPEN_EXISTING`；缺失 `-wal` 或 `-shm` 时直接拒退并返回 `ErrSharingViolation`。
3. **路径与隔离防护不降级**：祖先目录防替换（无重解析点、无 `FILE_SHARE_DELETE`）、三文件均为单硬链接普通磁盘文件、`ExactPath` 规范路径核验、`NativeParent` 授权目录边界均保持生效；活跃 `-journal` 仍返回 `ErrHotJournal`。
4. **数学无撕裂与无死锁**：
   - 仅检查 `_SHM_DMS`（字节 128）存活（写者已退则自动回切阶段 1 重试一次），随后以 `LOCKFILE_FAIL_IMMEDIATELY` 非阻塞获取 `_SHM_DMS`（128）、`WAL_CKPT_LOCK`（121）、`WAL_RECOVER_LOCK`（122）及单个 `WAL_READ_LOCK(k)`（`k ∈ 1..4`，优先复用 `aReadMark[k] == mxFrame` 的槽，否则取槽 4 字节 127）的**共享锁**；绝不锁 `WAL_WRITE_LOCK`（120），不阻塞写者，任一加锁失败立即全量解锁后退避，杜绝死锁；
   - 仅读取 `-shm` 字节 `0..119`，严格避开 Windows 强制字节锁区间 `120..135`；
   - 校验双份 `WalIndexHdr`（`0..47` 与 `48..95` 一致、`iVersion == 3007000`、`isInit == 1`、主机字节序与 `aCksum` 匹配）；
   - `pageView` 与 `FreezeReadOnly` 严格截止在 `mxFrame`（`mxFrame == 0` 时不读 WAL），并核对 `-wal` 头部 `aSalt` 与第 `mxFrame` 帧累计校验和等于 `hdr.aFrameCksum`，以 `hdr.nPage * pageSize` 定界，不读未提交尾部。
5. **有界重试与及时释锁**：默认活库等待重试预算 `LiveWALTimeout = 3s`，随时响应 `ctx` 取消；`FreezeReadOnly` 拷贝完成即释锁，`WithProtectedSnapshot` 在 `visit` 返回时通过 `defer` 释锁。
6. **真占用继续披露**：无 `-shm` 的非 WAL 写占用、持续独占 checkpoint/recovery 或重试超时仍返回 `ErrSharingViolation`，不静默吞错、不覆盖已有历史。
7. **查询沙箱与隐私范围不变**：继续仅通过 `readervfs` 暴露虚拟视图，强设 `PREPARE_NO_VTAB`、`DBCONFIG_TRUSTED_SCHEMA=false`、`DBCONFIG_ENABLE_VIEW=false`、`PRAGMA query_only=ON; PRAGMA temp_store=MEMORY`；不新增读取字段，不改变共同同意修订。

## 3. 改动范围

### 3.1 `internal/core/sqliteengine`
- `capture.go`：`FreezeOptions` 新增 `AllowLiveWAL bool`、`LiveWALTimeout time.Duration`（默认 3s）；新增 `FreezeReadOnlyContext(ctx, path, maxBytes, opts)`（`FreezeReadOnly` 委托其实现）。
- `wal_shm.go`：解析并校验 `-shm` 字节 `0..119` 的双份 `WalIndexHdr` 与 `WalCkptInfo`（`nBackfill`、`aReadMark[0..4]`），复用 `wal.go` 的 `walChecksum`。
- `live_wal_windows.go` / `live_wal_other.go`：Windows 活跃 WAL 严格只读钉住引擎（祖先锁、三文件打开与单硬链接核验、热 journal 检查、`_SHM_DMS` 存活探针、非阻塞 4 共享锁、有界重试、`NativeParent` 兼容与非 Windows 占位）。
- `capture_windows.go`：统一 `withExternalSnapshotFiles` 调度冷库主路径与活库回退，同时支撑 `captureFrozen` 与 `withProtectedPages`。
- `paged_snapshot.go` / `wal.go`：支持可选 `walPin`（按 `mxFrame` 精确截止、验证 `aSalt` 与 `aFrameCksum`、`nPage` 定界）。

### 3.2 调用方统一接入（四处一并开启）
- **ZCode**（`internal/core/source/zcode/adapter.go`）：`WithProtectedSnapshot` 开启 `AllowLiveWAL: true`。
- **CCS 手动导入**（`internal/core/ccsimport/reader.go`）：改用 `FreezeReadOnlyContext(ctx, ...)` 并开启 `AllowLiveWAL: true`。
- **Antigravity CLI 工作区索引**（`internal/core/source/antigravity/workspace.go`）：`FreezeReadOnly` 开启 `AllowLiveWAL: true`。
- **Antigravity CLI 会话补模型**（`internal/core/source/antigravity/native_models.go`）：在保留 `NativeParent` 授权目录核验前提下开启 `AllowLiveWAL: true`。
- **文档同步**：更新 `docs/stats-semantics.md` 与 `CLAUDE.md` 中关于 Windows 外部 SQLite 活库读取的口径说明。

## 4. 分阶段 TDD 与验证

1. **阶段 1（`WalIndexHdr` 与 `walPin` 边界）**：针对真实 `ncruces/go-sqlite3` 生成的 `-shm` 验证头解析，构造半提交/坏校验/尾部未提交帧反例，跑通 `wal_shm_test.go` 与 `paged_snapshot_test.go`。
2. **阶段 2（Windows 活库 WAL 引擎）**：覆盖真实活跃 WAL 写者并发读、高频写入 + auto-checkpoint 并发 `--race` 压测、写者退出回切冷库、裸写句柄/热 journal/独占 checkpoint 超时/`ctx` 取消/重解析点/多硬链接/`NativeParent` 防护/`maxBytes` 限额，跑通 `live_wal_windows_test.go`。
3. **阶段 3（四大调用方集成回归）**：分别为 ZCode、CCS、Antigravity 工作区与会话补模型补充活跃 WAL 并发测试，同时保留既有裸写句柄忙态回归；运行受影响包普通与 `--race` 测试、双模式 `go vet`、`build_inputs.py --check`、`mygo i18n check`。
