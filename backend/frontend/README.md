# 原版前端本地构建

项目列表和编辑器沿用 Ayakaleaf Pro 的 `project/list-react.pug`、`project/ide-react.pug`、React 入口和生产 Webpack 配置。构建把页面模板、静态资源和上游锁定的 Socket.IO 客户端写入 `backend/frontend/dist`。Go 使用会话数据渲染用户、CSRF 和脚本 nonce。项目列表通过 `POST /api/project` 读取项目，编辑器通过 Go 路由鉴权后获取项目信息，再通过原版的 Socket.IO 协议读取文件内容。

## 构建与运行

在仓库根目录运行以下命令。使用独立安装的 Node.js 24 和 npm。当前上游版本的构建基线是 Node.js 24.18.1。

```sh
./backend/frontend/build.sh
```

构建为上游依赖和生成文件使用临时目录。Yarn 按上游发布流程在临时目录解析工作区依赖，前端构建省略 Node 文件服务使用的原生校验和扩展。Webpack 使用上游生产配置打包项目列表和编辑器入口。

Go 进程使用 `SYNTROFIC_TEX_FRONTEND_DIR` 指向已生成的目录。构建阶段可以通过 `OVERLEAF_APP_NAME` 设置页面名称，通过 `SYNTROFIC_TEX_UI_LOCALE` 选择上游语言。运行阶段只需要 Go 应用和这份构建产物。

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

浏览器用例使用本地测试会话和项目数据，验证原版项目列表挂载、项目链接、样式加载和请求携带 CSRF。编辑器用例使用测试用 Socket.IO 和历史接口，验证进入有权限的项目后，原版编辑器能打开文件并在 CodeMirror 中显示源文件。产品集成用例将实际 Go 会话传入同一个浏览器脚本，从本地产品读取文件，也可在 CodeMirror 输入文本后检查下载接口已返回变更。
