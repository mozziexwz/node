# 文章、公开页面与站点设置 API

浏览器使用会话 Cookie，写请求需要 `X-CSRF-Token`。JSON 使用 camelCase，时间为 Unix 毫秒，响应不缓存，错误为 `{ "error": "中文说明" }`。

## 页面与可见性

| 地址 | 访问者 | 说明 |
|---|---|---|
| `/` | 所有人 | 控制台。未登录显示登录页，登录后使用 `#视图` 切换页面 |
| `/home` | 访客 | 公开主页，内容来自「系统设置 → 主页与 SEO」 |
| `/news`、`/news?category=分类` | 访客 | 公开文章列表 |
| `/news/{id}` | 访客 | 公开文章详情；不存在或未公开时页面状态码为 404 |

访客能读到一篇文章的条件同时满足：

1. 系统设置「公开文章区（主页 / 文章页）」（`publicArticles`）开启；
2. 文章已发布（`published:true`）；
3. 文章已公开（`public:true`）。

`public` 默认是 `false`，升级前的文章也按未公开处理。会员在控制台「公告/教程」中仍能读到全部已发布文章，不受 `public` 和 `publicArticles` 影响。`/news` 对所有人只展示公开文章。

## 文章（控制台）

Article 字段：`id,title,category,summary,body,published,public,pinned,sort,createdAt,updatedAt,attachments`。`title` 1–240 字节，`category` ≤80 字节，`summary` ≤300 字且不含控制字符，`body` ≤512000 字节。正文按 Markdown 保存，只在浏览器经 DOMPurify 净化后渲染，显示规则见下文「文章显示规则」。

- `GET /api/articles`：登录会员读取已发布文章，返回 `{articles,notice}`。**未登录一律 401**，公开阅读改用下文的 `/api/public/*`。`notice` 是下文的页面公告，关闭时为 `null`。
- `GET /api/admin/articles`：管理员读取全部文章（含草稿），返回 `{articles,notice}`；`notice` 始终返回完整的页面公告（包括已关闭的），供管理员在页面上编辑。
- `POST /api/admin/articles`、`PUT /api/admin/articles/{id}`：管理员保存。更新时保留服务端的 `sort`、`pinned`、`createdAt` 与附件，避免旧编辑器覆盖新排序。
- `POST /api/admin/articles/{id}/visibility`：管理员只修改 `{published?,public?}`，至少提供一项，返回 `{articles}`。列表上的「发布 / 取消发布 / 公开 / 取消公开」使用此接口，不会把旧标题或正文写回。
- `POST /api/admin/articles/{id}/move`、`/pin`、`DELETE /api/admin/articles/{id}`、附件上传与删除：见控制台既有行为，成功后公开内容立即刷新。
- `GET /api/articles/{article}/attachments/{id}`：管理员可下载任意附件；会员需要「文章附件下载」开启且文章已发布；访客还需要文章满足上文三个公开条件。下载始终是 `application/octet-stream` 附件。

页面公告显示在「公告/教程」最上面，保存在系统设置的 `newsNotice` 键，管理员在该页点「编辑公告」，通过 `PUT /api/admin/settings` 提交 `{newsNotice:{...}}`，写入设置审计，公开快照随即失效。

| 字段 | 规则 |
|---|---|
| `enabled` | 是否显示；关闭时保留文字，会员和访客都看不到 |
| `title` | ≤40 字，不能换行 |
| `body` | ≤600 字 Markdown，可换行；显示规则同文章正文 |
| `linkText` / `linkHref` | 可选按钮，≤12 字 / 站内路径或 `https://`，两项要一起填写 |
| `public` | 同时显示在公开文章页 `/news` |
| `updatedAt` | 最后保存时间，由服务端写入 |

开启时 `title` 和 `body` 至少填一项。读取时再次校验，不合规的存量值回落为关闭。

## 公开接口

公开接口不需要登录、不读取会话，也不经过整站备份闸门；数据来自 15 秒内存快照，文章、设置或备份恢复成功后立即失效。每个来源（IPv6 按 /64 归并）每分钟最多 300 次，超出返回 429。

- `GET /api/public/home` → `{home:HomeConfig,site,newsEnabled,articles:Summary[],launcher:Launcher,localApp:Launcher}`。`articles` 为最新的 `home.latestCount` 篇；`home.showLatest` 为 `false` 或文章区关闭时为空数组。`launcher`、`localApp` 见下文「MSBOOST 启动器下载」「MSBOOST 本地版下载」。
- `GET /api/public/launcher` → `{launcher:Launcher,localApp:Launcher}`。控制台「MSBOOST 启动器」「MSBOOST 本地版」页面、部署和中转页面的本地版提示卡、使用指南使用，与主页读取同一快照。
- `GET /api/public/articles` → `{enabled,site,contactEmail,articles:Summary[],notice}`。按「固定在前、手动排序、新文章在前」排列；文章区关闭时 `enabled:false`、`articles:[]`。`notice` 是页面公告，只在开启且勾选 `public` 时返回，否则为 `null`。
- `GET /api/public/articles/{id}` → `{article,attachmentsEnabled,site,contactEmail}`；不可见时 404。

`site` 为 `{siteName,homeTitle,newsTitle}`。Summary 字段：`id,title,category,summary,pinned,createdAt,updatedAt,attachmentCount`；未填写摘要时由正文去除 Markdown 标记后截取前 120 字。详情 `article` 另含 `body,attachments`。

## 主页与 SEO 设置

- `GET /api/admin/site` → `{home,seo,defaults:{home,seo}}`，仅管理员。
- `PUT /api/admin/site` 接受 `{home?,seo?}`（至少一项），校验后保存并返回同上结构。保存记录写入内容审计。

HomeConfig：

| 字段 | 规则 |
|---|---|
| `eyebrow` | ≤60 字 |
| `titleLine1` / `titleLine2` | 必填 / 可选，各 ≤40 字；第二行橙色显示 |
| `subtitle` | ≤300 字，可换行 |
| `points` | 最多 4 项，每项 ≤20 字 |
| `primaryCta` / `secondaryCta` | `{text≤12,href}`；文字为空时不显示按钮，有文字时必须有链接 |
| `features` | 最多 6 项 `{title≤20,desc≤60,target?}`。`target` 为 `#msboost`、`#relay`、`#launcher`、`#local` 时点击卡片滚动到主页对应区块（区块关闭或本地版未发布时卡片不可点），也可以是站内路径或 `https://` 链接 |
| `showExplain` | 是否显示「什么是 MSBOOST？」「什么是中转服务器？」两段说明 |
| `showLauncher` | 是否显示启动器下载区 |
| `msboost` | `{eyebrow≤20,title≤30,lead≤300,nodes,points}`：`title` 必填，`lead` 可换行；`nodes` 为示意图的正好 3 格，`points` 为 1–3 条要点 |
| `relay` | `{eyebrow,title,lead,direct,via,myth≤200,truth≤200,points}`：前三项同上；`direct` 为直连示意图正好 3 格，`via` 为经过中转示意图正好 4 格，`myth` / `truth` 为「常见误解」「实际上」，可换行 |
| `version` | 配置版本，由服务端写入 |
| `showLatest`、`latestCount` | 是否显示最新文章；数量只能为 3 或 6 |
| `notice`、`noticeHref` | 公告横幅 ≤120 字，链接可选 |
| `contactEmail` | 可选，必须是有效邮箱 |

示意图格子与要点均为 `{title≤20,desc}`，示意图说明 ≤40 字，要点说明 ≤120 字。`lead`、`myth`、`truth` 中的 `**文字**` 显示为加粗，其余按纯文本显示。

升级时，管理员从未改过的旧默认文案（主标题第一行、副标题、三张功能卡片）会换成新默认文案，改过的保留原样；标题仍为旧文案的前两张卡片补上 `#msboost`、`#relay` 跳转。旧配置中没有的新字段使用默认值，因此升级后说明区和下载区默认显示。

SEOConfig：`siteName`（必填 ≤40）、`homeTitle`、`newsTitle`（必填 ≤80）、`description`（≤200）、`keywords`（≤200）、`ogImage`、`allowIndexing`。

所有链接只接受以 `/` 开头的站内路径（不能以 `//` 开头）或 `https://` 地址，拒绝 `javascript:`、`data:`、`http://` 等。读取时再次校验；备份恢复或手工改动后不合规的值会回落为默认值。

## MSBOOST 启动器下载

保存在系统设置的 `launcher` 键，由管理员通过 `PUT /api/admin/settings` 提交 `{launcher:{...}}` 修改，写入设置审计；公开快照随即失效。所有字段都是公开信息。

| 字段 | 规则 |
|---|---|
| `version` | 字母、数字和 `. - +`，≤32 字符 |
| `releasedAt` | `YYYY-MM-DD` |
| `downloadUrl` | 只接受 `https://`，≤500 字符，不能含空白、控制字符或用户名密码；`#/?code=` 这类片段原样保留。留空表示尚未发布 |
| `backupUrl` | 规则同上，可选；需要先有 `downloadUrl` |
| `sha256` | 可选，64 位十六进制，保存为小写 |
| `notes` | 可选，Markdown，≤5000 字，可含换行和制表符 |
| `updatedAt` | 最后保存时间，由服务端写入 |

填写 `downloadUrl` 时必须同时填写 `version` 和 `releasedAt`。读取时再次校验，不合规的存量值回落为未发布。未发布时主页和控制台显示「启动器下载地址尚未发布」，管理员可从控制台直接进入设置页。

## MSBOOST 本地版下载

MSBOOST 本地版是在用户自己电脑上通过 SSH 部署节点和中转的 Windows 程序，SSH 不经过本站。下载信息保存在系统设置的 `localApp` 键，管理员提交 `{localApp:{...}}` 修改；字段、校验、审计和快照失效与启动器完全相同。

只有 `downloadUrl` 非空（已发布）时，网站才显示本地版的入口：主页「什么是 MSBOOST？」的「不想填 SSH？用本地版」按钮和 `#local` 区块、会员菜单「MSBOOST 本地版」、部署 MSBOOST 和配置中转服务器（自备中转、生成中转码）页面的提示卡、使用指南第 2 步的提示和按钮。未发布时这些入口全部隐藏；管理员菜单始终保留该页面，未发布时显示「本地版下载地址尚未发布」并可进入设置页。网站看不到本地版的部署，使用指南进度不受影响。

## 启动器和本地版的使用指南

两份使用指南作为静态页面随网站发布：`/guides/launcher.html`、`/guides/local.html`，访客不用登录也能打开。源文件在两个程序各自仓库的 `docs/guide/`；复制到 `apps/web/public/guides/` 时，两份指南末尾相同的脚本（目录高亮、点击放大截图）改为引用共用的 `guides/guide.js`，因为网站的 Content-Security-Policy 只允许同源脚本文件，测试会拒绝内联脚本和内联事件属性。入口只在下载卡上：启动器、本地版下载按钮旁的「使用指南」（控制台页面和主页区块共用这个组件），另外使用指南第 4 步的「启动器使用指南」直接打开启动器的指南；都在新窗口打开。

## 文章显示规则

控制台、文章页、主页的启动器更新内容和编辑器预览使用同一套规则（`apps/web/src/markdown.ts`），对已发布的文章同样生效：

- 回车即换行；第一个空行分段，之后每多一个空行保留一行高度。
- 行首空格和行内连续空格保留宽度（制表符按 2 个空格）；缩进不再变成代码块，代码请用 ``` 包住。列表靠缩进嵌套，行内代码和代码块中的文字原样显示。
- `**文字**` 紧跟中文标点（如 `**注意：**内容`）也会加粗；`==文字==` 为高亮；`- [x]` / `- [ ]` 显示为任务清单。
- 表格放在可横向滚动的框里，不会撑宽页面；站外链接在新窗口打开（`rel="noopener noreferrer"`），图片延迟加载。

管理员编辑器为 CodeMirror 6，只在打开文章编辑器时下载；加载失败时退回普通文本框。

## 页面元信息、robots 与 sitemap

- 访问 `/home`、`/news`、`/news/{id}` 时，服务端在 `index.html` 中替换标题与描述，并加入 `og:*`、`twitter:card` 与 canonical。所有值经 HTML 转义。canonical、`og:url` 与 sitemap 需要配置 `PUBLIC_URL`。
- 文章页标题为「文章标题 · 站点名称」，描述优先使用文章摘要。
- `allowIndexing:false` 时页面带 `noindex,nofollow`，`/robots.txt` 为 `Disallow: /`，`/sitemap.xml` 返回 404。
- 开启收录时，`/robots.txt` 允许 `/home`、`/news`，禁止 `/api/`，并给出 sitemap 地址；`/sitemap.xml` 列出主页、文章列表和全部公开文章。

## 运营概览与审计（管理员）

- `GET /api/admin/overview`：原有 `users,tasks,routes,orders,tickets,version,database` 之外，向后兼容地新增 `activeMembers`（当前有效且 `active` 的会员数）、`paidReviewOrders`、`refundPendingOrders`、`openPaymentConflicts`（任一项大于 0 时首页红色提示并可跳转 `#orders`）、`openTickets`、`unreadTickets`、`onlineAgents`/`totalAgents`、`onlineExecutors`/`totalExecutors`、`monthPaidOrders`/`monthPaidCents`（按原 `paidAt` 归入本月的 `paid` 订单，金额为分，退款单不计入），以及 `backupUsedPercent`/`backupStatus`（`normal`、`warning`、`exceeded`）/`backupEstimatedAt`/`backupEstimatedBytes`。容量需要整份状态编码，由每小时任务计算并缓存，复用备份容量页的判定（80 MiB 内容预算的 90% 为 `warning`，超过 100 MiB 硬上限为 `exceeded`）；尚未统计时不返回这几项。容量邮件分两档：首次进入 `warning` 发一次，估算达到 90 MiB 再发一次，回落到 68 MiB 以下才重置；邮件记录类型为 `capacity_alert`。
- `GET /api/admin/audit?limit=&q=&source=`：合并 `audit`（`identity`）、`commerce_audit`（`commerce`）与 `content_audit`（`content`）三类记录，按时间从新到旧；每条另带 `source` 与 `actorEmail`（按操作者当前账号解析，原记录只存 ID）。`source` 为 `all`（默认）或上述三者之一，其他值 400；`q` 不区分大小写地匹配动作、操作者、对象和操作者邮箱；返回 `{events,total}`，`total` 为筛选后的总数。后台「平台管理 → 系统审计日志」展示该接口。
- 结构化日志使用标准库 `log/slog`：写事务超过 200 ms 记录 `slow store transaction`；易支付回调记录校验失败、付款冲突与转人工的原因码；管理员审计动作记录动作、操作者与对象 ID，不记录原因、备注、金额以外的敏感值、密钥或签名。

## v2.18.0 补充

文章排序、置顶和发布/公开切换的响应除 `articles` 外还返回 `notice`（管理员可见的完整公告）。前端合并更新，不再因列表变更丢失公告编辑区。

## v2.19.0 补充

- `GET /api/admin/overview` 向后兼容地补充只读告警计数：`abnormalAgents`、`offlineAgents`、`degradedAgents`、`recoveryAgents`、`firewallPendingAgents` 与 `legacyBillingTunnels`（含旧版入口计费多跳规则的隧道数），供管理端运营概览顶部异常栏与侧栏告警徽标共用同一路 60 秒可见轮询展示。
- 管理员读取工单列表（`GET /api/tickets`）与回复工单（`POST /api/tickets/{id}/replies`）返回每张工单的只读 `userEmail` 字段（不持久化，普通会员视图不返回）；回复接口同时返回更新后的 `ticket` 对象，便于前端原地追加回复并同步刷新未读数。
- 新增管理员有界只读速搜接口 `GET /api/admin/search?q=...`（管理员鉴权 + 限频，`q` 去首尾空白后须为 2–64 字符，否则 400）：在只读事务内扫描用户邮箱、订单号、用户中转规则 ID/端口、中转节点名、隧道名和工单标题/邮箱，每类最多返回 5 条 `{kind,id,label,sub,view,filter}`；不索引执行机，不返回执行机出口 IP、支付链接、密封规则或任何密钥。
