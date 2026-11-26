# 给 oekit 提交的改进需求

把 `miwifi-exporter` 整体重构到 oekit 之上时踩到的坑，逐条核实后提交。

正文即 issue 原文，与 GitHub 上的完全一致（提交时间 2026-10-18）。

## 闭环状态（2026-11-26 复核）

**9 条全部在上游修好了。** 2026-11-26 把 oekit 全模块升到最新后逐条核对：

| 文件 | 仓库 | Issue | 状态 | 上游落点 |
|---|---|---|---|---|
| `01-matrix-tools-versions-stale.md` | oekit/matrix-tools | [#5](https://github.com/oekit/matrix-tools/issues/5) | ✅ 已关闭 | versions.json 不再过期 |
| `02-site-llms-middleware-path.md` | oekit/oekit.github.io | [#9](https://github.com/oekit/oekit.github.io/issues/9) | ✅ 已关闭 | llms.txt 路径已修正 |
| `03-middleware-default-stack-skip.md` | oekit/middleware | [#15](https://github.com/oekit/middleware/issues/15) | ✅ 已关闭 | SkipPaths 已贯通 Response |
| `04-bootstrap-healthz-doc-example.md` | oekit/bootstrap | [#4](https://github.com/oekit/bootstrap/issues/4) | ✅ 已关闭 | 文档示例已修正 |
| `05-bootstrap-healthz-registry-singleton.md` | oekit/bootstrap | [#5](https://github.com/oekit/bootstrap/issues/5) | ✅ 已关闭 | `RegisterCheck` 同名覆盖 + 新增 `DeregisterCheck` |
| `06-hertz-newlogger-doc-accuracy.md` | oekit/hertz | [#10](https://github.com/oekit/hertz/issues/10) | ✅ 已关闭 | 改按判据描述 |
| `07-logx-parseloglevel.md` | oekit/logx | [#13](https://github.com/oekit/logx/issues/13) | ✅ 已关闭 | `ParseLogLevel` 改返回 `(Level, error)`，另补 `ParseLogLevelOr` |
| `08-concurrency-singleflight-shared.md` | oekit/concurrency | [#18](https://github.com/oekit/concurrency/issues/18) | ✅ 已关闭 | 补 `DoShared(ctx, key, fn) (T, bool, error)` |
| `09-core-config-env-over-file.md` | oekit/core | [#2](https://github.com/oekit/core/issues/2) | ✅ 已关闭 | 补 `config.ApplyEnvOverlay` |

`pkg/errors` 缺的 `New` 也补齐了（oekit/pkg#8，包内 `errors/std.go`），
于是「同一进程只允许一套 errors 包」的类型同一性红线可以完整执行。

### 本项目吃到的红利

升级不只是版本号前进——下面每一条都是**因为升级才能做**的事，
详见 CHANGELOG「升级：oekit 全模块升到最新」：

| 上游能力 | 落到本项目的什么 |
|---|---|
| `breaker.WithBreakerStateChangeEvent` / `WithBreakerLabels` | `miwifi_exporter_breaker_state` / `miwifi_exporter_breaker_transitions_total` |
| `singleflight.DoShared` | `miwifi_exporter_scrape_shared_total` |
| `concurrency#377` 默认 Classifier 修正 | 落到自定义 `IsRetryable`（默认 Classifier 的修正覆盖不到自定义实现） |
| `healthz.MarkClosed` | `internal/shutdown` 包：关停期探针立刻失败 |
| `mw.InfraPaths()` | 探活路径豁免走上游单源 |
| `pkg/errors.New` / `logx.ErrKey` | 双 import 与字符串字面量收口 |

## 未被采纳的两条自省

写这份清单时有两条初稿被自己否掉了，因为核实后发现是**我的错**而不是 oekit 的：

- 「`httpjson` 无法按状态码分类」——实际 `StatusError.Code` 字段已存在，`RetryConfig.Retryable` 钩子也有，完全够用。是我的使用场景需要更细的错误语义（403 = stok 失效需重登、404 = 端点不存在需停探），不属于 httpjson 的职责范围。
- 「`hertz` 与 `middleware` 的日志桥接文档互相矛盾」——实际 middleware 的 README 根本没提 `WithService`，是我把两段不相干的文档记混了。
