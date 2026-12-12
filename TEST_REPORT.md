# 最近一次测试报告

## 测试环境

2026-12-12，免费云（AMD EPYC 9754 4 核、7.4 GiB、Debian 13）。在独立 git worktree（分支 `wallpaper-later`，基于 master `402a378`）中开发和测试，不使用生产目录、数据和容器。Go 在 `golang:1.27.3-alpine`（`CGO_ENABLED=0`、`-tags nodynamic`）运行，前端在 `node:24.22.1-alpine`，浏览器测试在 `mcr.microsoft.com/playwright:v1.63.0-noble`（Chromium、Firefox、WebKit）。S3 行为由仓库自带的 S3 模拟服务和 `httptest` 提供，没有连接 xhosts。耗时测量的容器限 4 核，与生产相同。

## 测试方法

- 先写测试：`wallpaper_later_test.go` 中的 4 项先在改动前的代码上跑 3 次。这 4 项是：排队时先进相册、等待中照片被删、等待中照片换了版本、并发上传在进相册时完成。
- 实现后新增 4 项：后补存量满了就当场做；后补只在空闲时开始，并给新照片留一个名额；启动时清掉留下的原图；删掉的照片编号被同内容的新文件用上时，不算已排队。`TestStorageEventLogsWhereTimeWent` 关闭后补，继续测当场做壁纸时的计时。
- 新测试连续跑 10 次。
- 故意改坏 4 处，确认测试会失败：上传仍等壁纸就绪；后补不等照片读取结束；已排队的照片再来通知时不查排队；排队只按照片编号和版本识别。
- 耗时：一次性测试（不提交）模拟 24 张 6000×4000 或 4000×6000、平均 6.9 MB 的 JPEG 同时到达，4 个名额，每 20 ms 采样一次 Go 堆。改动后跑两次 24 张、三次单张；同一时段在改动前的 master `402a378` 上跑一次 24 张作对比。
- 另用一次性测试打印真实的日志行，核对 `wallpapers=later` 和 `wallpapers later` 两种行的字段。
- 最终提交：`gofmt -l`、`go vet`、Go 全量测试、前端 typecheck、单元测试和构建；清空 `photos/` 和测试数据目录后，跑全部浏览器测试。

## 测试结果

- 改动前：排队时先进相册一项 3 / 3 失败：`c.jpg entered the album while others waited, its wallpapers should come later`。其余 3 项通过，作为守护测试。
- 改动后：8 项新测试连续 10 次全部通过。
- 故意改坏：
  - 上传仍等壁纸：失败，报 `图片已保存，图库处理失败：图片处理尚未完成`。
  - 后补不等读取结束：两项失败，分别报 `wallpapers of c.jpg were made before b.jpg entered the album` 和 `put-off wallpapers started while a photo was being read`。
  - 不查排队：第一版测试没有发现。原因是第二次通知在照片进相册前就到了，被合并成一次处理。改为照片进相册后再发一次通知，之后 3 / 3 失败，日志显示这次又读了一次原图（`get:1`）。
  - 只按编号和版本识别：失败，报 `queued: true for the old file, true for the new one`。
- 24 张一批（单位 ms，改动后为两次的范围）：

  | 字段 | 改动前 `402a378` | 改动后 `4616e02` |
  |---|---|---|
  | `album_ms` 进相册，中位 | 20,301 | 7,079–7,147 |
  | `album_ms` 进相册，最长 | 40,693 | 10,659–10,668 |
  | `wait_ms` 等锁和名额，中位 | 18,131 | 5,247–5,261 |
  | `wallpaper_ms` 壁纸完成，中位 | 26,691 | 32,983–37,232 |
  | 全部壁纸完成 | 44,969 | 51,419–52,858 |
  | Go 堆峰值 | 1,635 MB | 1,388–1,433 MB |

  改动后 24 张中有 23 张的壁纸交给后台，最后一张当场做。在识别方式的小改动之前，同样测过两次，结果一致：进相册中位 7,147–7,162 ms，全部壁纸完成 51,382–52,612 ms。
- 单张：3 次进相册 727–732 ms，壁纸完成 4,123–4,155 ms，没有交给后台。与 #10 测得的 0.73 s、4.09–4.15 s 相同。
- 日志行：
  - 排队时的照片记 `wallpapers=later`，没有 `wallpaper_ms`。
  - 后台做完的 `wallpapers later` 行：`head=1`（保存前的版本校验），`get=0`（没有重读原图）。
  - 最后一张照片当场做，记 `wallpaper_ms`。
- 最终提交 `4616e02`：
  - `gofmt`、`go vet` 无输出；Go 200 项通过、0 项失败（`TestQueryScale` 需 `BIJIN_QUERY_SCALE=1` 才运行，本次未跑）。
  - 前端 typecheck 通过，单元测试 47 / 47，构建通过。
  - 浏览器测试第一次 132 / 133：WebKit 里的 `a refused confirmation shows its reason inside the dialog and going back clears it` 报浏览器已关闭，并留下 6.2 GB 的崩溃转储。这个文件在 WebKit 上重复 3 遍，30 / 30 通过；整套再跑一次，133 / 133 通过（6.6 min），没有崩溃转储。
- 生产数据目录所在磁盘剩余 80 GB（只读查看），可以放下 2 GiB 的后补原图上限。

## 测试结论

批量上传时照片进相册的时间缩短到原来的约三分之一，单张不变。全部测试通过，未部署。

未测项：
- 模拟的存储在本机，不含到 xhosts 的网络延迟和生产照片的实际大小分布。
- 进程在后补过程中重启：只单独测了启动时清掉原图，以及扫描补缺失壁纸（已有测试）；没有真的在后补途中重启进程。
- `TestQueryScale` 压力测试未跑。
