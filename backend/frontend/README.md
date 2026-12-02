# 原版前端本地构建

项目列表、编辑器和邀请页沿用 Ayakaleaf Pro 的 Pug 模板、React 入口和生产 Webpack 配置。构建把页面模板、静态资源、Socket.IO 客户端和 Go/Wasm 协作模块写入 `backend/frontend/dist`。Go 使用会话数据渲染用户、CSRF 和脚本 nonce。项目列表通过 `POST /api/project` 读取项目。编辑器在原有界面中通过 Go/Wasm 合并正文，并通过已认证的 Socket.IO 连接同步。

## 构建与运行

在仓库根目录运行以下命令。Go 用于构建 Wasm，独立安装的 Node.js 24 和 npm 用于上游静态资源。当前上游版本的构建基线是 Node.js 24.18.1。

```sh
./backend/frontend/build.sh
```

构建为上游依赖和生成文件使用临时目录。Yarn 按上游发布流程在临时目录解析工作区依赖，前端构建省略 Node 文件服务使用的原生校验和扩展。Webpack 使用上游生产配置打包项目列表和编辑器入口。

Go 进程使用 `SYNTROFIC_TEX_FRONTEND_DIR` 指向生成的目录。页面名称默认使用 Syntrofic TeX，可在构建时用 `OVERLEAF_APP_NAME` 覆盖。`SYNTROFIC_TEX_UI_LOCALE` 设置初始语言。原版语言菜单选择的语言保存在账户中，账户设置、项目列表和编辑器均使用该语言。运行阶段只需要 Go 应用和这份构建产物。

```sh
cd backend
export SYNTROFIC_TEX_FRONTEND_DIR="$PWD/frontend/dist"
go run ./cmd/syntrofic-tex serve
```

应用的项目页需要配置 PostgreSQL 和 OIDC。账号从已登录会话获取。

## 验证

`go test ./internal/webpages` 检查页面与资源路由、用户数据转义和 CSP。运行浏览器验证前，构建前端并安装协作原型锁定的 Playwright 依赖。

```sh
npm ci --prefix prototypes/collaboration
cd backend
SYNTROFIC_TEX_CHROME='/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' \
  go test -run 'TestBuilt(ProjectList|Editor)InBrowser' -v ./internal/webpages
```

浏览器用例验证原版项目列表挂载、项目链接、样式加载和请求携带 CSRF。编辑器用例先使用测试 Socket.IO 验证 CodeMirror 打开文件。产品集成用例使用实际 Go 会话、PostgreSQL 和两个标签页，验证并发、撤销重做、断线和页面重载后原版界面与服务器保存结果一致。

### 与固定版本并排截图

在本机回环地址启动固定的 Ayakaleaf Pro 6.3.4。使用独立普通账号，名字设为 `TeX Local`，外观使用系统主题，语言使用英语。用 Blank Project 创建唯一的项目，保留生成的 `main.tex`，再添加 `sections/intro.tex`。两个环境使用相同的产品名称和可选集成配置。

将参考账号的 Playwright `storageState` 保存到本机文件。另建下列夹具 JSON，`lastUpdated` 取登录后 `POST /api/project` 返回的项目时间，`storageState` 路径相对于夹具 JSON。会话文件只用于本机，勿提交到仓库。

```json
{
  "baseURL": "http://127.0.0.1:55834",
  "storageState": "reference-session.json",
  "projectID": "reference-project-id",
  "projectName": "Visual parity example",
  "email": "visual-matrix@example.invalid",
  "lastUpdated": "2026-12-02T12:00:00Z"
}
```

在 `backend` 目录运行，使用可丢弃的 PostgreSQL 数据库、同一台机器的 Chrome 和已构建的前端。启动连接夹具数据库的 Go 编译工作进程，使两端都能自动生成示例项目的 PDF 预览，然后采集已渲染的桌面编辑器。

```sh
SYNTROFIC_TEX_VISUAL_DATABASE_URL="$VISUAL_TEST_DSN" \
SYNTROFIC_TEX_CHROME='/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' \
SYNTROFIC_TEX_FRONTEND_DIR="$PWD/frontend/dist" \
SYNTROFIC_TEX_VISUAL_REFERENCE=/tmp/visual-reference.json \
SYNTROFIC_TEX_VISUAL_OUTPUT=/tmp/tex-visual-report \
  go test -run '^TestProductVisualParity$' -count=1 -v ./cmd/syntrofic-tex
```

矩阵覆盖 1400×900 和 390×844、系统浅色和深色的项目列表、编辑器与展开目录，也涵盖桌面上的新建文件、共享和外观设置。程序保留两端的原始 PNG、逐像素差异、可见 DOM 的文字和位置，并记录变动像素数与边界。报告保留环境配置造成的差异，便于逐项验收。
