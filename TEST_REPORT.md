# 最近一次测试报告

## 测试环境

2026-12-12，免费云（AMD EPYC 9754 4 核、7.4 GiB、Debian 13）。在独立 git worktree（分支 `issues-7-10`，基于 master `94eb775`）中开发和测试，不使用生产目录、数据和容器。Go 在 `golang:1.27.3-alpine`（`CGO_ENABLED=0`、`-tags nodynamic`）运行，前端在 `node:24.22.1-alpine`，浏览器测试在 `mcr.microsoft.com/playwright:v1.63.0-noble`（Chromium、Firefox、WebKit）。S3 行为由仓库自带的 S3 模拟服务和 `httptest` 提供，没有连接 xhosts。#7 的测量以只读方式挂载生产的壁纸与缩略图目录，容器限 1 核。

## 测试方法

- #7：在生产缓存目录上测量按照片编号 Glob 的耗时，与精确文件 Stat 和 WebP 编码对比。测量程序不在仓库里。
- #9：只移动代码，比较拆分前后的非空行。
- #8：新增 `TestShareChangesOnlySharedIndex`。先在合并前的代码上运行；再故意让全库索引跟分享版本走，确认测试失败，然后恢复。
- #10：新增 `TestStorageEventLogsWhereTimeWent`，并故意去掉 S3 请求计数，确认测试失败。另用一次性测试（不提交）模拟一批照片同时到达：24 张 6000×4000 或 4000×6000 的 JPEG，平均 6.9 MB，4 个名额（与生产相同）。
- 逐提交：4 个提交逐个检出，分别跑 `gofmt -l`、`go vet`、Go 全量测试、前端 typecheck 和单元测试。
- 最终提交：前端构建，清空 `photos/` 和测试数据目录后跑全部浏览器测试。

## 测试结果

- #7：生产缓存 18,431 个壁纸文件，Glob 中位 9.1 ms、p99 20.5 ms；18,350 个缩略图文件，中位 8.8 ms、p99 20.1 ms。精确 Stat 一个文件 3.3 µs。WebP 编码 3840×2160 约 3.7 s，1440×2560 约 1.6 s。
- #9：拆分前后共 586 个非空行，完全相同，只是换了文件。
- #8：新测试在合并前的代码上通过（守护测试）。全库索引改为跟分享版本走之后失败：`sharing rebuilt the full index (snapshot 1 -> 2)`。
- #10：去掉请求计数后测试失败：`logged 0 HEAD / 0 GET, storage saw 8 / 1`。测试中一张新照片的日志行为 `ms=138 delay_ms=0 wait_ms=68 remote_ms=63 head=7 get=1 other=0 album_ms=132 wallpaper_ms=138`。
- #10 批量模拟：总耗时 49.7 s。下表为 24 张照片的统计：

  | 字段 | 中位 | 最长 |
  |---|---|---|
  | `album_ms` 进相册 | 23,932 ms | 46,358 ms |
  | `wallpaper_ms` 壁纸完成 | 30,495 ms | 49,709 ms |
  | `wait_ms` 等锁和名额 | 21,793 ms | 44,614 ms |
  | `remote_ms` 存储请求 | 320 ms | 565 ms |

  每张都是 7 次 HEAD、1 次 GET。壁纸完成的中位数与生产日志中批量时的 29.0 s 相当。
- 逐提交：4 个提交各自通过：`gofmt`、`go vet` 无输出，Go 全量 `ok`（约 54.5 s），前端 typecheck 通过，单元测试 47 / 47。
- 最终提交 `b61f3d6`：Go 192 项通过、0 项失败（`TestQueryScale` 需 `BIJIN_QUERY_SCALE=1` 才运行，本次未跑），前端构建通过，浏览器测试 133 / 133 通过（6.6 min）。

## 测试结论

#7–#10 已处理，全部测试通过，尚未部署。

未测项：
- 批量模拟的存储在本机，不含到 xhosts 的网络延迟。生产上存储请求实际占多少时间，要上线后看真实批量的 `remote_ms`。
- 模拟用的照片大小和数量是假设的，不是生产上传的实际分布。
- `TestQueryScale` 压力测试未跑。
