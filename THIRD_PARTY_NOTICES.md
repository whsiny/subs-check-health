# 第三方来源与许可声明（THIRD PARTY NOTICES）

本项目是 [`beck-8/subs-check`](https://github.com/beck-8/subs-check) v1.6.6 的修改版（fork），新增了节点健康度采样与筛选模块。
以下列出本次改造涉及的上游项目、被移植的代码以及各自的许可证。

---

## 0. 当前修改版说明

- 修改版仓库：<https://github.com/whsiny/subs-check-health>
- 上游项目：[`beck-8/subs-check`](https://github.com/beck-8/subs-check)
- 基线版本：上游 `v1.6.6`
- 许可证：**GNU General Public License v3.0**（仓库根目录 `LICENSE` 保留上游原文）
- 修改版主要新增内容：
  - 独立健康度模块：SQLite 节点池、周期采样、Bettbox 健康度评分与 Cost、保护期、冷却期、历史样本和删除策略；
  - 健康度 Web 页面 `/admin/health` 及只读 API；
  - 健康度运行参数配置化（采样间隔、并发、超时、保护期、冷却期、历史保留等）；
  - 健康度日志精简、无候选节点时跳过空的正式检测流水线；
  - 清空健康度历史并重置保护期的接口；
  - GitHub Actions 构建 GHCR 容器镜像。

---

## 1. subs-check（本项目上游基线）

- 项目地址：<https://github.com/beck-8/subs-check>
- 许可证：**GNU General Public License v3.0**（见仓库根目录 `LICENSE`）
- 关系：本仓库以其 `v1.6.6` 为基线，保留原有 `LICENSE`，未改变许可证。

本项目整体继续以 **GPL-3.0** 分发。

---

## 2. Bettbox（健康度算法来源）

- 项目地址：<https://github.com/appshubcc/Bettbox>
- 许可证：**GNU General Public License v3.0**（其 `README` 的「开源协议」章节声明为 GPL-3.0 License）
- 参考版本：**`1.20.6`**
- 被移植的源文件：`core/delay_store.go`

### 移植范围

`health/score.go` 是对上述源文件中延迟评分算法的**逐项移植**，包括：

- 固定算法参数：`delayHalfLife` / `delayDedupWindow` / `delayQuickWindow` /
  `delayMinScoreTests` / `delayShrinkTests` / `delayShrinkPrior` / `delaySpikeRatio` /
  `delaySpikeMargin` / `delaySwingFloor` / `delaySpikeScale` / `delayRankOffset` /
  `delayPenaltyWeight` / `delayAvailabilityPower` / `delayClusterGap` / `delayOutageMinNodes` /
  `delayClusterHoldLimit` / `delayEpoch` / `delayHourSpan` /
  `delayIdleAgeRatio` / `delayConfidentTests` / `delayFirstAllowance` / `delayFirstRatio`
- 小时分桶与每小时 Median / P90 / Spike 统计
- 时间衰减、加权 Median / 加权 P90、Swing、SpikeRate、Penalty、Availability、Score、Cost
- 异常聚集保护（`filterDelayOutages` / `isDelayOutage`）
- 样本写入延迟与重载后失败样本保护（`health/queue.go`）
- 打包编码中的数值钳位（小时 19bit、计数 6bit、延迟 14bit、分位 13bit）
- 健康度首次连接延迟容差（`First` 非 unified 序列及 `(First-100)/3` 排名延迟下限）

`health/score_reference_test.go` 中的对照实现同样转写自该源文件，仅用于测试。

### 已声明的差异

- 存储层不同：Bettbox 使用 bbolt 存放「小时桶 + 原始尾巴」，本项目在 SQLite 中保存原始样本并派生小时聚合；
- 采样已开启 `UnifiedDelay`（对齐 Bettbox 面板默认），样本上的 `unified` 标志恒为真，因此去掉；
- 异常聚集按**节点指纹**而非节点名称计数不同节点（名称可重复且会被 `SaveConfig` 改写）。

---

## 3. Mihomo（运行期依赖，非代码移植）

- 项目地址：<https://github.com/MetaCubeX/mihomo>
- 使用版本：**`1.19.34`**（Go module `github.com/metacubex/mihomo`）
- 许可证：**GNU General Public License v3.0**
- 使用方式：作为 Go 依赖被引用（`go.mod`），健康度采样直接调用其原生 `URLTest` 接口；
  本项目**未复制**其源码。

---

## 4. 许可证兼容性说明

三者的许可证均为 **GPL-3.0**，因此将 Bettbox 的 GPL-3.0 代码移植进同样为 GPL-3.0 的 subs-check
是许可兼容的。分发本修改版时必须：

1. 保留 `LICENSE`（GPL-3.0）与版权声明；
2. 保留本声明文件，不得移除上游项目署名；
3. 若对外分发二进制，需按 GPL-3.0 提供对应完整源代码。
