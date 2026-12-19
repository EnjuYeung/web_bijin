# 代码文件导览

这份文档用于帮助第一次接触项目的人快速了解各文件的职责。项目是一个单进程 Go 应用：启动后扫描设置页中的对象存储、维护 SQLite 索引、缩略图和随机壁纸，支持网页向现有 S3 上传图片、按相册填写作者与模特（可用外部识别服务给出建议）、接收对象存储的上传通知，并同时提供登录、接口、公开的随机壁纸接口和前端页面。

## 建议阅读顺序

1. `README.md`：了解项目用途和使用方法。
2. `ARCHITECTURE.md`：了解技术栈、数据流和主要设计。
3. `main.go`、`config.go`：了解程序如何启动。
4. `source.go`、`photo_processing.go`、`scan.go`、`events.go`、`store.go`、`thumb.go`、`wallpaper.go`：了解照片如何进入图库并生成壁纸；其他照片排队时壁纸由 `wallpaper_later.go` 稍后补，名额在 `work_slots.go`；壁纸的接口和表在 `wallpaper_http.go`、`wallpaper_store.go`。
5. `server.go`、`auth.go`、`totp.go`、`upload.go`：了解页面、接口、登录和两步验证。
6. `sharing.go`、`share_store.go`、`batch_sharing.go`、`batch_store.go`：了解原图分享与按相册批量分享。
7. `frontend/components/album-app.tsx`、`frontend/components/photo-gallery.tsx`、`frontend/app/globals.css`：了解浏览器界面。

## 图片服务

| 文件 | 职责 |
|---|---|
| `original_access.go`、`storage_browser.go` | S3 签名的有效期与缓存、两类授权、来源身份；保存存储时模拟相册和其他网站的浏览器请求，验证跨域规则 |
| `cas.go`、`derivative_http.go`、`derivative_gc.go` | 按摘要发表成品、短事务引用、按用途访问、缺图恢复和每日自动清理（一次处理全部积压） |
| `image_migration.go`、`image_rollback.go` | 核对现有索引与文件，导入旧壁纸，按最新 SQLite 数据导出旧格式 |
| `legacy_original.go` | 旧库照片缺少格式时，按预期版本读取原图前 512 字节认出真实格式并补录：分享或修缺图时当场补一张，其余由启动后的后台任务补完，各存储分别计失败次数并记住停下的位置 |
| `service_stats.go` | 进程启动以来的服务统计：各图片入口的状态码、签名失败、访客与入库两类存储请求、缺图、回收和生成名额占用；扫描后记一行 `service totals` 日志，也供设置接口读取 |
| `deploy/rustfs-bijin-cors.conf`、`deploy/rustfs-bijin-location.conf` | xhosts 的 Nginx：`jan` 对象路由的跨域规则与脱敏日志 |
| `deploy/bijin-share-proxy.conf` | 1Panel 的 OpenResty：分享路由的脱敏反代配置 |
| `image_limits.go` | 各格式的像素上限与高像素 JPEG 独占名额的判断 |
| `photo_recovery.go` | 启动时按清单重试同一版本曾被拒绝的照片 |
| `frontend/components/photo-thumbnail.tsx`、`frontend/components/gallery-skeleton.tsx` | 瀑布流和相册封面的缩略图占位、地址刷新与有次数上限的自动重试，读取中的占位块 |
| `frontend/tests/seed_s3.py`、`s3_fixture.py` | 给 Playwright 创建隔离的 S3 图库 |

## Go 后端

| 文件 | 作用 |
|---|---|
| `main.go` | 程序入口。初始化配置、SQLite、扫描器、缩略图、登录、页面服务（:5001）和可选的上传通知服务（:5002），并处理安全退出。 |
| `config.go` | 读取环境变量，整理监听端口、数据目录、时区、扫描间隔、缩略图并发数和上传通知（端口与令牌）等配置。 |
| `storage.go` | 对象存储配置：字段校验与默认值（Endpoint、Bucket、前缀、Region、寻址方式、大图直连与浏览器访问地址），以及 SQLite `storages` 表的增删改查与补列迁移。 |
| `settings.go` | 设置页接口：读取各来源状态、上传通知状态、壁纸统计与服务统计、添加/修改/删除对象存储、测试连接；Secret Key 只写不读。 |
| `server.go` | 注册 HTTP 路由，提供照片、相册、缩略图（不可变缓存）、原图（302 到预签名地址；签名失败 502、照片或来源不存在 404）、登录背景（302 到一张壁纸）、公开随机壁纸和健康检查（只给 `ok` 与时区）接口，并内嵌前端文件；所有写接口在注册时统一经过同源（+ JSON）门禁，经 HTTPS 访问时发送 HSTS。 |
| `sharing.go` | 校验分享许可和源对象元数据，签发前再次核对代次，访客使用按方法签名的短时 302 |
| `share_store.go` | SQLite 分享记录与迁移、照片改变 / 删除时撤销的触发器、同一次分享幂等复用、修改代次防止迟到操作恢复许可，失败的复制请求只撤销它所见版本与代次的许可；已分享查询条件、各相册已分享数量与缓存失效。 |
| `batch_sharing.go` | 按相册批量分享的接口与执行器：登录和同源门禁、单任务进程内逐张处理、取消 / 重试、执行轮次隔离，复制链接时并发核对来源。 |
| `batch_store.go` | 批量分享的 SQLite 记录：任务与逐张结果的建表、范围核对与创建、开始 / 取消 / 中断、逐张许可与结果同事务提交、48 小时保留与按需清理；运行中的详情只带失败项。 |
| `upload.go` | GUI 上传：同源与路径校验、现有 S3 目标、条件预签名与保存验证、进程内任务状态，以及消费照片处理结果来判断完成与重试（照片进相册、壁纸已就绪或已交给后台即完成）。 |
| `auth.go` | 校验用户名、密码和动态码（请求体最多 16 KiB，只读请求体），按 IP 输错锁定，生成签名 Cookie（经 HTTPS 时带 Secure），只放行本站路径作为登录后的返回地址，保护需要登录的页面和接口；退出登录删除当前设备的 Cookie 并请浏览器清本站缓存。 |
| `totp.go` | 两步验证：动态码计算（RFC 6238）、密钥解析与生成，以及 `bijin two-step` 子命令的终端二维码和确认流程。 |
| `scripts/two-step.sh` | 在服务器上一键开启 / 更换 / 关闭两步验证：确认动态码后改写 `.env`、换会话密钥并重建容器。 |
| `store.go` | 管理 SQLite 照片索引，包括建表、查询、更新、按来源计数和删除；提交每次变化后更新缓存版本，来源统计按照片版本复用；保存照片时在事务内核对读取时的存储身份；数据库权限收紧为 0600。 |
| `query_cache.go` | 不可变的版本缓存、同一缓存的单次构建、按数量/字节/空闲时间限制的 LRU，以及照片提交后的失效规则；缓存锁与数据库等待分开。 |
| `query_photos.go` | album_path 回填与部分索引、轻量图库 ID 集合（全库与已分享共用同一读取函数，失效规则分开：开关分享不打乱全库顺序）、按 seed 缓存随机顺序、游标二分定位与本页主键查询、大图地址的照片排在第一页最前、相册汇总及索引选封面。 |
| `query_wallpapers.go` | 随机壁纸的筛选条件、轻量候选与有上限的筛选缓存，先按照片均匀抽取再抽规格，最终查询重新检查当前版本和筛选条件。 |
| `source.go` | 多 S3 来源、按来源版本的条件读取、S3 元数据、配置快照和错误分类 |
| `scan.go` | 定时或按需逐个扫描图片源，边列举边并发处理新增、变化、删除和损坏的图片，缩略图提交后接着生成壁纸、给缺壁纸的旧照片补生成；单个来源失败只保留它自己的索引，扫描期间新加的照片不被清理。 |
| `events.go` | 上传通知：校验令牌后立即应答，后台按 key 向存储 Stat 当前状态再入库或删除，同 key 合并、临时失败重试，并记录通知状态；每次处理按 `sync_trace.go` 分段记日志。 |
| `sync_trace.go` | 一次通知处理的分段计时：等锁和名额、存储请求的耗时与 HEAD / GET / 其他次数（在 S3 客户端传输层计数）、进出相册与壁纸完成的时刻；随 context 传递，扫描和缺图请求不带，调用即无操作。 |
| `photo_processing.go` | 逐图处理模块：处理列举对象、同步当前源状态、取得匹配版本的缩略图、按版本清理；内部安排可取消的每图锁、生成名额、来源版本校验和缩略图/索引/壁纸提交顺序，按调用方决定壁纸当场做、可后补或不做，返回明确的完成与重试事实。 |
| `thumb.go` | 同盘暂存、解码与 EXIF 方向、WebP 缩略图、旧 JPEG 兼容读；能否使用与实际打开是同一个判断 |
| `work_slots.go` | 暂存与生成两种名额，记录正在读取或排队的照片数；后补的壁纸只在没有照片读取或排队时取生成名额，并给新照片留一个。 |
| `wallpaper.go` | 随机壁纸的生成：规格与方图规则、按 Sharp 方式取整的缩放、WebP 编码（不需要锁）与保存（锁内校验版本，经 `cas.go` 发表文件并登记引用）、成品是否齐全的检查；单图版本、锁和提交顺序仍由 `photo_processing.go` 控制。 |
| `wallpaper_later.go` | 壁纸后补：照片进相册时如有其他照片排队，留下已下载的原图（合计上限 2 GiB）交给后台；后台空闲时解码编码，在锁内确认照片仍是这个版本再保存，记 `wallpapers later` 日志。 |
| `wallpaper_http.go` | 随机壁纸的公开接口：参数解析、`/v1/backgrounds/random`（跳转或 JSON）、`/media/sha256/…webp`、跨域头与预检；`publicHeaders` 也供分享链接使用。 |
| `wallpaper_store.go` | 旧壁纸表的建表，新旧两种壁纸记录的合并读取、登记与删除、当前版本过滤，记录真实格式并解除 GIF 的壁纸，以及设置页的壁纸统计。 |
| `meta.go` | 处理照片标题、格式和日期等通用信息。 |
| `order.go` | 计算带 seed 的照片 rank、解析和生成 rank/id 游标，排序与分页由 query_photos.go 复用。 |
| `album.go` | 定义直接父目录相册、根目录标识和相册显示名称，校验相册路径；数量、最早时间和最新封面由索引查询聚合。 |
| `organize.go` | 相册作者与模特：`people`、`album_people` 两张表的建表，名字规范化（空白、Unicode 合成、长度、控制字符），设置、改名（同名合并）、删除、失效清理的事务规则，以及 `GET /api/people`；写入只经 `POST /api/organize`。 |
| `organize_receipts.go` | 整理相册 Go adapter：统一修改、事务内结果与 SQLite 回执、固定编号去重、核对及有上限的清理水位；复用人物写入规则。 |
| `recognizer.go` | 识别服务：`recognizer` 单行配置表、校验（服务、地址、Key、模型名、推理强度）、配置 / 测试 / 识别接口；按当前相册与名单组织提示内容，逐条检查回答（只补空项、名单写法、新名字、最多 10 位模特）。只给建议，不写入作者 / 模特。 |
| `recognizer_clients.go` | 识别服务请求：Claude 走官方 Go SDK 的 Messages API（JSON 格式约束、effort），其余走手写的 OpenAI 格式（JSON Schema、`reasoning_effort`，不支持时去掉重试一次）；50 秒期限与中文错误原因。 |
| `genphotos.go` | 生成本地测试照片和异常文件，不参与正式程序构建。 |

## 前端

| 文件 | 作用 |
|---|---|
| `frontend/app/layout.tsx` | Next.js 页面外壳、元数据（不含标题）和首屏主题/侧栏偏好脚本，不请求用户数据。 |
| `frontend/app/page.tsx`、`frontend/app/login/page.tsx` | 首页与登录页静态导出入口；登录页标题「Juen's」，首页标题由 `album-app.tsx` 按当前页面渲染。 |
| `frontend/components/album-app.tsx` | 标题、导航、桌面字标折叠与手机顶部菜单、按需加载设置页、上传页、整理页与视图选择；顶部「管理分享」开关（只显示链条图标，只在相册列表与单本相册页，默认收起）；侧栏底部退出登录，其他标签页退出或返回键恢复旧页面时转到登录页。 |
| `frontend/components/photo-gallery.tsx` | 游标分页、虚拟瀑布流、hash 大图（首次加载时该照片排在第一位，未加载的地址重新开始而不逐页查找）、大图序号与照片信息（点击所属相册名进入对应相册）、键盘/触摸切换（等待下一页只属于发起的照片）、焦点和滚动恢复；已分享筛选切换重置分页，停止后移出筛选结果。 |
| `frontend/components/albums.tsx` | 文件夹相册封面、数量、「作者 · 模特」、封面左上角分享标记、作者 / 模特多选与分享状态单选筛选（本次访问内保留）、排序工具（名称 / 作者 / 模特 / 添加日期与升降序）、空态与重试。 |
| `frontend/components/option-select.tsx` | 基于 Base UI Select 的单选下拉，与名字下拉同一套弹层样式；用于相册排序、整理页的填写情况、设置页的寻址方式和上传页的保存位置；项目里不再使用原生下拉。 |
| `frontend/lib/album-organizer.ts` | 整理相册 deep module：已确认资料 + 未确认意图的最新预览、临时人物身份、页面内统一顺序、明确拒绝、待确认 / 核对 / 原编号重试与保存状态。 |
| `frontend/lib/organize-http.ts` | 正式 HTTP adapter：读取资料、统一保存、回执核对与失败分类；验证返回的编号和资料格式。 |
| `frontend/components/organize-panel.tsx` | 整理页：筛选（改筛选清空勾选）、卡片标题旁的图标数量（相册数、作者 / 模特人数、失效记录数）、表头（全选、按相册 / 作者 / 模特排序，窄屏与网格变精简栏，吸顶）、列表 / 网格视图（网格用 subgrid 对齐）、底部批量栏、名单编辑；通过整理相册 module 的 interface 提交操作，展示最新预览及核对 / 重试入口，未完成时离开提醒；每行识别按钮（单本，或已勾选时弹窗确认后识别所选）、提示行（进度、汇总、失败、「接受全部建议」）与行内识别建议。 |
| `frontend/lib/recognition.ts` | 识别建议 module：所给相册的前 100 本、每 20 本一批顺序请求、进度与还在等待的相册、单批失败不影响其他批、汇总文字、忽略 / 接受后丢弃、离开即停止。 |
| `frontend/lib/recognition-http.ts` | 识别建议的 HTTP adapter：`POST /api/recognize` 并检查响应格式。 |
| `frontend/components/person-picker.tsx` | 基于 Base UI Combobox 的名字下拉：筛选、复用已有名字、输入新建（用作筛选时只选不建），作者单选、模特多选，可全程用键盘操作。 |
| `frontend/lib/albums.ts` | 相册排序规则（中文排序器、没填的排最后）、作者 / 模特与填写情况筛选、按相册统计名单、排序与筛选偏好的读写（整理页的排序和视图另存）和「作者 · 模特」文字。 |
| `frontend/lib/names.ts` | 名字清理与比较：身份与服务器同一规则（只忽略英文字母大小写），输入筛选忽略全部大小写；整理 module、名字下拉、相册筛选共用。 |
| `frontend/components/photo-sharing.tsx` | 大图中的原图分享：状态、复制 / 停止、手动复制、响应协议校验与写回答丢失后的核对、关闭 / 切图取消旧操作。 |
| `frontend/components/batch-sharing.tsx` | 相册列表与单本页共用的批量分享：核对弹窗（被拒绝的原因显示在弹窗内）、提交、进度、任务恢复、取消、重试、复制与手动复制；已结束的任务只在本页发起时自动显示，否则收在「查看最近的批量任务」后面；只在任务结束时通知分享变化。 |
| `frontend/lib/share-batches.ts` | 批量任务的响应校验、读取、开始 / 重试 / 取消与列表。 |
| `frontend/lib/sharing.ts` | 单图与批量分享共用：分享地址格式、分享变化通知（区分来自大图还是批量任务）、点击时先占用剪贴板的复制。 |
| `frontend/components/settings-panel.tsx` | 三个子页（对象存储 / 识别服务 / 随机壁纸）：标准标签页键盘操作、地址 `tab` 参数、扫描失败标记，未选中的卡片只隐藏；来源卡片、校验表单、添加/编辑/测试/删除对象存储、浏览器访问地址、上传通知状态与服务统计、识别服务卡片、随机壁纸卡片（数量与可复制的接口地址）；扫描中短时刷新。 |
| `frontend/components/recognizer-settings.tsx` | 设置页「识别服务」卡片：服务、接口地址、只写的 API Key、模型名、推理强度；测试（不保存）、保存、删除。 |
| `frontend/components/upload-panel.tsx` | 上传页：读取保存位置（标题右侧下拉）、选择 / 拖入文件、显示批次与操作；离开提醒读取 module 的待完成事实。 |
| `frontend/lib/upload-batch.ts` | 上传批次 module：名单与位置、四路执行、停止、保存核对、续查 / 处理重试、失效与旧回调隔离；`hold()` 协调浏览器离开决定，暂缓后续请求；视图只重建变化的行、统计按差值增减，通知按轮合并、进度按帧合并。 |
| `frontend/lib/upload-http.ts` | 上传 HTTP / XHR adapter：协议验证、有界请求和保存核对，向批次提供外部事实。 |
| `frontend/lib/upload.ts` | 非递归文件选择 / 拖入读取，XHR 进度、取消，取消等待。 |
| `frontend/components/login.tsx` | 登录表单（开启两步验证时显示动态码框）、错误与锁定提示、退出后的「已退出登录」提示并通知其他标签页、安全返回地址。 |
| `frontend/components/ui/` | 官方 shadcn/ui Base UI 组件；统一语义颜色、按钮状态、表单与对话框。 |
| `frontend/lib/utils.ts`、`frontend/postcss.config.mjs` | 合并样式类名的小工具；Tailwind 的 PostCSS 配置。 |
| `frontend/lib/api.ts`、`frontend/lib/preferences.ts` | 现有 Go API 的类型与请求（成功但内容读不出时按结果未知报错，不当作空数据）、格式化、主题与桌面侧栏偏好、窄屏菜单状态。 |
| `frontend/app/globals.css` | 令牌到 Tailwind / shadcn 的映射、各页面布局、响应式与减少动态规则。 |
| `tokens.css` | 主图库与登录页共享的颜色、字体、间距、动效、圆角和侧栏尺寸；在构建时合并进静态 CSS。 |
| `frontend/next.config.ts`、`frontend/scripts/export.mjs` | Next.js 静态导出、生成 JavaScript / CSS 的 gzip 副本，并复制到 Go 内嵌目录 `web/`。 |
| `frontend/package.json`、`frontend/package-lock.json`、`frontend/components.json` | 前端依赖、可复现安装与 shadcn 配置。 |

## 测试

| 文件 | 作用 |
|---|---|
| `album_test.go` | 测试文件夹相册的分组、命名、封面、添加日期和过滤。 |
| `sharing_test.go` | 原图分享：四种格式的真实字节与两跳跳转、生命周期、并发、临时故障、元数据不变与核对中换图、分页及门禁、访客不占站长的名额；版本控制的桶里重传相同内容后的扫描、旧链接与重新分享。 |
| `cas_test.go` | 成品目录：共用字节时公开与私有权限分开、失败的发表只留受保护孤儿、损坏文件先修复再引用、24 小时保留与清理，一次清理上千个积压且试算数量一致。 |
| `derivative_repair_test.go` | 缺图恢复：缩略图与壁纸丢失后按同一地址重建、每日清理只删没人用的文件（含旧格式目录）、每日核对发现同长度损坏、修复队列有上限且同图只做一次。 |
| `image_migration_test.go` | 旧版数据目录的原地迁移（可重跑、不访问存储、旧地址不变）、损坏文件使迁移停止、分享代次不变，以及回滚导出后停止的分享仍停止，空的旧缩略图重新生成或返回 503。 |
| `legacy_original_test.go` | 真实格式补录（含扩展名与内容不符）、只读文件头、存储故障后再试、换图后不误记，一个存储或一批坏图不挡住其余照片，GIF 的壁纸解除、启动校正与不再生成，私人地址随格式更新，首次分享只发一次 HEAD；重新分享已换的原图会结束旧链接，数据目录只允许一个进程。 |
| `service_stats_test.go` | 服务统计：访客一次只记一次 HEAD 且不读原图，入库读取单独计数，设置接口返回。 |
| `share_outage_test.go` | 读取中换图后旧复制请求不撤销新分享；缺桶、存储目录不可访问时保留照片与分享（链接 503、恢复后可读），真实删除仍立即失效（含同前缀的其他对象）。 |
| `photo_lead_test.go` | `first` 让大图地址的照片领先第一页：只在同一相册 / 已分享范围内、已在本页的移到最前不重复、不存在时不改动。 |
| `batch_sharing_test.go` | 批量分享：真实 HTTP、来源、SQLite、并发交错、旧执行轮次、重启中断与原图字节。 |
| `frontend/tests/sharing.spec.ts` | Chromium / WebKit 的真实复制、外站引用、手动复制、回答丢失、「只看已分享」与手机布局。 |
| `frontend/tests/review-fixes.spec.ts` | 浏览与批量分享的边界回归：等待下一页时后退或点上一张不跳图、大图地址一次请求显示且找不到时立即提示、批量失败原因「显示更多」。 |
| `frontend/tests/batch-sharing.spec.ts` | Chromium / WebKit 的批量操作、复制、恢复、筛选、确认弹窗内显示被拒绝的原因、任务处理中「只看已分享」不重读而结束时只读一次、「管理分享」默认收起与收起清理、照片页没有「管理分享」、封面分享标记与分享状态筛选、已结束结果只在发起页自动显示及手机布局。 |
| `recognizer_test.go` | 识别服务：配置校验与门禁、Key 只写不读 / 同服务沿用 / 换服务重填、假 OpenAI 格式服务上的请求内容（无 temperature、JSON Schema、推理强度）与逐条检查、去掉 JSON Schema 重试、各类失败与 50 秒期限、假 Claude 服务上的 Messages API 请求、测试不保存。 |
| `organize_test.go` | 作者 / 模特（全部经 `applyOrganize` / `POST /api/organize`）：名字规范化、替换 / 顺序 / 清空 / 大小写复用、重开数据库后仍在、改名合并与删除、登录 / 同源 / JSON 门禁、非法输入、失效记录与清理。 |
| `organize_receipts_test.go` | 回执与资料原子提交、失败回滚、并发重复请求、重启、丢失 HTTP 响应后核对、名字 / 同源 / 登录校验、容量 / 时间上限及旧编号不重做。 |
| `frontend/tests/recognition.test.mjs` | 受控 adapter 验证识别建议 module：每 20 本一批、最多 100 本、顺序与进度、等待中的相册、单批失败、替换旧建议、丢弃字段、停止后忽略迟到回答；`npm run test:recognition`。 |
| `frontend/tests/album-organizer.test.mjs` | 受控响应 adapter，通过 module 的 interface 验证连续选择、三类操作顺序、名单投影、临时名字、失败恢复、读取交错、Unicode 身份及离开后停止发送；`npm run test:organizer`。 |
| `frontend/tests/names.test.mjs` | 名字清理与身份规则和服务器一致（`Élise` / `élise` 是两个人），输入筛选忽略大小写；`npm run test:names`。 |
| `frontend/tests/organize-saving.spec.ts` | Chromium / WebKit + 真实 Go / SQLite：延迟旧响应、批量 / 单行 / 名单交错、断线核对、原编号重试、明确拒绝、保存中的切页 / 关标签页 / 退出登录。 |
| `frontend/tests/organize.spec.ts` | 整理页与相册页：新建与复用名字、填写情况 / 作者 / 模特筛选与批量设置、名单折叠与改名 / 合并 / 删除、行内错误、自绘排序下拉与刷新后保持、相册页筛选（打开相册返回后仍在、新标签页清空）、键盘操作、320–1470 px 双主题与已选项对勾同行；表头全选与按列排序、填写后不跳位、排序与视图记忆、改筛选清空勾选、网格视图与精简栏、吸顶表头与底部批量栏、标题旁的数量与失效提示。 |
| `frontend/tests/organize-grid.spec.ts` | 整理页网格（Chromium / WebKit / Firefox 各跑一遍）：真实尺寸的竖图封面、长名称、识别服务已配置、直接以网格打开，五种宽度下封面紧贴名称、名称 / 作者 / 模特框对齐、勾选框与识别按钮在封面两角。 |
| `auth_test.go` | 测试登录（含无脚本表单登录、请求体上限、不从网址读账号密码）、登录后返回地址只留在本站、HTTPS 下 Cookie 带 Secure 与 HSTS、公开健康检查只给 `ok` 与时区、退出登录（只退当前设备、只清缓存、未登录可退、拒绝别的网站与 GET）、Cookie、访问保护和相关 HTTP 行为。 |
| `two_step_test.go` | 测试 RFC 6238 官方样例、时间容差、密钥格式与拒绝启动、动态码单次使用、按 IP 锁定与解锁、旧登录失效、终端二维码逐点还原和开启确认流程。 |
| `frontend/tests/logout.spec.ts` | 退出登录（Chromium 与 WebKit 各跑一遍）：侧栏底部位置、收起、手机菜单与横屏布局、提示与重新登录回首页、偏好保留、返回键不回相册、真实浏览器配置下缓存的缩略图被清掉、其他标签页跟着退出、上传中先询问且选留下不退出、已过期时可退出、别的网站不能让人退出。 |
| `frontend/tests/two-step.spec.ts` | 两步验证登录页：只用密码时不显示动态码框；开启时必填、错码提示、用过的码被拒、下一个码可用、按 IP 锁定与提示，桌面与手机截图。 |
| `assets_test.go` | 验证导出资源的门禁边界，以及 gzip 解压内容、MIME、缓存与拒绝压缩时的回退。 |
| `frontend/tests/album.spec.ts`、`frontend/playwright.config.ts` | Playwright 实际浏览器回归：登录、照片/相册、大图、设置表单（含大图直连：浏览器跟随 302 直接向存储取原图）、主题/品牌交互与响应式、随机壁纸卡片与复制、别的网站无 Cookie 引用壁纸、登录页背景为壁纸、成功但内容读不出的响应显示重试。 |
| `frontend/tests/recognition.spec.ts` | 设置页识别服务卡片（测试不保存、Key 不返回、同服务沿用、换服务需重填、删除、320 px）与整理页识别建议（所选相册弹窗确认与按页面顺序发送、单本识别、勾选时点未勾相册只识别它、已填满 / 根目录不可点、取消不发送、超过 100 本的提示、只补空项、新名字标记、接受 / 忽略 / 全部接受、手动填写后隐藏、未配置时无识别列、进度、转圈与失败不改资料）。 |
| `frontend/tests/settings.spec.ts` | 设置页子页：默认对象存储、切换只显示一张卡片且不增加历史、地址直达与回退、键盘与读屏、宽屏竖排居中与侧栏同款选中样式、窄屏一排四等分（320 / 375 / 768 px，双主题）、滚动时固定与切换回顶部、只标扫描失败、切换不丢表单与进行中的测试、读取中与读取失败、服务统计行。 |
| `frontend/tests/recognizer_fixture.py` | 仅监听本机 127.0.0.1:18095 的 OpenAI 格式假识别服务，按模型名正常 / 延迟 / 回答非 JSON，并记录收到的请求。 |
| `frontend/tests/s3_fixture.py` | 仅监听本机的 S3 浏览器测试服务，使用生成的测试图片，接受预签名读写、条件写入与任务元数据，并按 `response-*` 参数返回响应头，含一个只允许相册跨域的桶，记录浏览器发出的 Origin，不连接真实桶。 |
| `upload_test.go` | 上传核心验收：保存/索引/缩略图/壁纸、身份与来源检查、非法路径/图片、并发同名不覆盖、旧本地上传被拒绝、S3 现有凭据与坏图误报回归。 |
| `upload_verification_test.go` | 核对已保存原图、S3 内存与真实对象差异、不存在与故障、冲突、流式断传和鉴权。 |
| `frontend/tests/upload-batch.test.mjs` | 通过批次 interface 与受控 adapter 验证执行顺序、传输次数、四路上限、停止 / 失效及恢复，以及大批量时只重建变化的行、每次通知的统计与逐行重算一致。 |
| `frontend/tests/upload-recovery.spec.ts` | Chromium / WebKit 的真实 Go / S3 响应丢失、逐项恢复、停止、离开提醒与任务失效。 |
| `frontend/tests/upload.spec.ts` | 单/多图、S3 直传、文件夹直属图片、多文件夹拖入不读取子目录、失败重试、同名跳过，以及两种主题与 320–1440 px 布局。 |
| `scan_test.go` | 测试照片扫描、格式识别和异常文件处理；清理消失照片时一张暂时查不了不影响其余照片。 |
| `order_test.go` | 测试随机排序和游标分页。 |
| `query_test.go` | 缓存分页与旧顺序一致、开关分享只重建已分享索引、字段/目录迁移、图片与人物失效、过期候选过滤、来源统计、查询计划、计数不等数据库、并发与 LRU 淘汰。 |
| `query_scale_test.go` | 显式启用的 10 万/20 万条独立元数据 HTTP 压测，验证响应内容、5 并发热态/冷态/深分页、缓存构建次数及内存；不读取生产图片。 |
| `legacy_query_test.go` | 旧全量查询和排序只作为测试参照，与已有回归兼容，不编译进正式程序。 |
| `meta_test.go` | 测试照片标题和格式。 |
| `path_test.go` | 测试路径安全，防止访问照片目录之外的文件。 |
| `source_test.go` | 测试来源键分派、多来源同名路径、单来源失败隔离、删除来源清理、V1/V2 列举、Region 识别、连接测试和错误提示。 |
| `storage_browser_test.go` | 保存存储时的跨域检查：只允许相册、跳转后被拒、方法 / 请求头 / 可读响应头缺失、空桶，以及设置接口的提示。 |
| `settings_test.go` | 测试对象存储字段校验、SQLite 增删改查与 id 不复用、设置接口的登录保护与同源检查、JSON 限制、Secret 不外泄和完整生命周期。 |
| `s3fake_test.go` | 测试用的最小 S3 服务：V1/V2 列举、Region 查询、HEAD/GET、请求头或预签名参数的密钥检查、版本 ID 与上传时间、可调读取延迟。 |
| `events_test.go` | 上传通知：新建/覆盖/删除、真实 RustFS 报文解码、令牌与忽略规则、重试、同 key 合并；同一张图多路触发只读一次、扫描并发数、扫描期间新增照片不被清理。 |
| `events_trace_test.go` | 通知日志的分段计时（关闭壁纸后补，测当场做的情况）：记录的 HEAD / GET 次数与存储实际收到的一致，读原图的延迟计入 `remote_ms`，单名额时后到的照片有等待时间，合并的第二轮只查一次版本，删除只发一次 HEAD 和一次确认列举。 |
| `wallpaper_later_test.go` | 壁纸后补：排队时先进相册、空闲时补壁纸且原图只读一次（排队中的照片再来通知也不重读），等待中被删或换版本的照片不留旧壁纸，并发上传在进相册时完成，后补存量满了当场做，后补只在空闲时开始并给新照片留名额，删掉的照片编号被同内容的新文件用上时不算已排队，启动清掉留下的原图。 |
| `direct_test.go` | 大图直连：302 与预签名参数、同版本复用与新版本换地址、未登录拒绝、默认地址可下载；存储字段与旧表迁移；设置接口；并发与通知配置。 |
| `testdata/rustfs-event-*.json` | 从 RustFS 1.0 实际抓到的上传、删除、复制通知（身份信息已脱敏）。 |
| `photo_processing_test.go` | 模块与 HTTP 验收：旧列举不回退版本；用通道控制读取和等待，验证更新、删除、取消与壁纸未完成时浏览；补图返回当前版本、条件清理、坏图/GIF/壁纸失败结果、未变扫描零逐图请求；提交前删除或改动存储时不保存照片，重启检查正常。 |
| `review_fix_test.go` | 审查问题回归：失败恢复、坏图、缓存、并发、会话、S3 超时、EXIF、持久化和索引迁移。 |
| `image_limits_test.go`、`photo_recovery_test.go`、`store_migration_test.go` | 像素上限与独占名额、按清单重试只认同一版本、旧照片表补列。 |
| `local_source_test.go` | 测试用的本地目录照片来源，不编译进正式程序。 |
| `frontend/tests/image-service.spec.ts` | 缩略图只在登录后可读，外站可读取带签名的分享原图且跳转后的 Origin 为 null，只允许相册跨域的存储被拒绝；缩略图失败后的自动重试、换地址、次数上限与离开取消。 |
| `image_security_test.go` | 图片解码安全回归：TIFF 两种字节序的头部读取上限、非法 BMP 调色板的坏版本处理与正常替换、畸形图片上传拒绝且不保存原图。 |
| `wallpaper_test.go` | 随机壁纸：规格与取整（用 Sharp 实际尺寸）、生成→接口读取→替换→删除的完整生命周期、参数与 204/400、随机均匀、补生成只读一次、壁纸失败不影响相册、上传通知、登录背景、只公开两个路径、设置统计、旧库迁移。 |

## 构建与部署

| 文件 | 作用 |
|---|---|
| `Dockerfile` | Node 静态导出 → Go 内嵌编译 → 精简 Alpine 单进程运行镜像。 |
| `docker-compose.example.yaml` | Docker Compose 部署示例（免费云 + 1Panel）：`1panel-network`、只绑定本机的端口、目录挂载、环境变量、资源上限和健康检查。 |
| `.env.example` | 环境变量示例。 |
| `go.mod`、`go.sum` | Go 版本和第三方依赖清单。 |
| `.dockerignore` | 控制 Docker 构建时不进入上下文的文件。 |
| `.gitignore` | 控制不提交到 Git 的本地数据、照片、测试输出和部署配置。 |

## 项目文档

| 文件 | 作用 |
|---|---|
| `README.md` | 面向使用者的安装和操作说明。 |
| `ARCHITECTURE.md` | 当前技术栈、架构、功能和接口说明。 |
| `DECISIONS.md` | 仍然有效的技术和设计选择及其原因；被替代的见 Git 历史。 |
| `CONTEXT.md` | 术语表：账号、两步验证、动态码、保持登录、原图、壁纸、分享、识别等说法的统一叫法。 |
| `TESTING.md`、`TEST_REPORT.md` | 测试原则与验收顺序；最近一次实际测试的环境、方法、结果和结论。 |
| `design.md` | 界面设计约定，约束主图库、登录页和大图层共享的视觉语言。 |
| `CHANGELOG.md` | 记录各版本完成功能。 |
| `AGENTS.md` | 约束后续开发、测试、文档和部署工作的项目规则。 |
| `docs/agents/` | 工程技能（triage、to-tickets 等）读取的配置：issue 位置、分类标签、术语与决策文档的读写规则。 |

## 运行时目录

这些目录不是核心源码，通常不会提交到 Git：

- `photos/`：`genphotos.go` 生成的测试照片，由浏览器测试的假 S3 读取；正式程序不读取。
- `data/`：SQLite（照片索引、成品与引用、对象存储与识别服务配置、相册作者 / 模特、分享许可与批量任务）、会话密钥、成品（`objects/`）、临时文件（`tmp/`）和旧版缩略图、壁纸（`thumbs/`、`wallpapers/`）。
- `output/`：浏览器截图等测试产物。
- `web/`：Next.js 静态导出产物（仅 `.gitkeep` 提交）；Go 构建前必须生成。
- `frontend/node_modules/`、`.next/`、`out/`：安装依赖与构建缓存。
