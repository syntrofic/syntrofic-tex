# 实时协作原型

原型在本机回环地址提供独立的 CodeMirror 6 编辑页面。Go 服务使用 [Deln0r/ygo v1.57.0](https://github.com/Deln0r/ygo/tree/v1.57.0) 的 WebSocket 服务，浏览器通过 Go/Wasm 运行同一套协作引擎及同步客户端。页面负责转接 CodeMirror 事务和显示增量，断线重连与状态向量交换由 ygo 完成。

## 构建与验证

在本目录执行。Go 1.25 或以上、Node.js 和 npm 用于构建。浏览器测试使用本机 Google Chrome。

```sh
npm ci
npm run build
go test ./...
npm test
go run ./cmd/server
```

用两个窗口打开 `http://127.0.0.1:8091/?room=sample`，在任意窗口输入。修改 `room` 参数可测试独立文档。编译工具可用 `GO=/path/to/go` 指定，生成文件在 `dist/`。

自动化测试让两端在断线时修改同一位置，再检查合并、撤销本人的插入和替换 emoji 的结果。测试输出的耗时是一次本地编辑在浏览器里进入并返回 Go/Wasm 的同步耗时，包含 Unicode 校验和 CRDT 应用。网络传输、远端渲染和真实输入法的表现需要在产品集成时测量。Go 1.26.0 的去符号产物约 7.75 MB，gzip 后约 2.17 MB。

文档与撤销历史保存在进程和会话内存中。连接状态显示 ygo 握手状态。数据库提交后确认保存、ACL、持久化重进房间以及在线光标属于后续产品接入。

## Ayakaleaf 产品接入

- [CodeMirror 实时扩展](../../services/web/frontend/js/features/source-editor/extensions/realtime.ts) 中，`realtime` 创建 `EditorFacade` 并调用 `DocumentContainer.attachToCM6`。在该层替换 `ShareLatexOTAdapter` 和 `HistoryOTAdapter` 的协作读写，继续以现有 CodeMirror 事务、选区和滚动处理显示变更。上线验收覆盖远端插入与删除、撤销、拒绝、批注定位和修订装饰。
- [DocumentContainer](../../services/web/frontend/js/features/ide-react/editor/document-container.ts) 负责加载、切换、重连、离线恢复和保存状态。 [ShareJsDoc](../../services/web/frontend/js/features/ide-react/editor/share-js-doc.ts) 承载当前快照、提交和 flush。Go 适配层应维持 IDE 依赖的 `doc:changed`、`doc:saved`、`op:acknowledged`、`remoteop`、`externalUpdate`、`ranges:dirty` 与错误传播。内部的 `joinDoc`、`applyOtUpdate`、`otUpdateApplied` 可由新同步协议取代，编译等待的保存确认仍由数据库持久化驱动。
- 批注和修订追踪依赖文档范围与稳定标识，接入时需要映射到新文档模型并保留恢复后的范围刷新。编辑界面、工具栏、快捷键和模态框继续使用 Ayakaleaf 现有组件。原型通过自己的本地进程提供页面。
