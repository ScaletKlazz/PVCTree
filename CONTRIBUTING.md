# Contributing / 参与贡献

English and Simplified Chinese are both welcome in issues and pull requests. Please follow the [code of conduct](CODE_OF_CONDUCT.md) and report vulnerabilities through the [security policy](SECURITY.md).

## Development

1. Follow the [quick start](README.md) to run the UI with mock data, or use the local Agent and gateway when changing the API.
2. Keep changes focused. Include example PVC labels/access modes or the mock volume used when reporting a storage-related issue. Remove access tokens, private paths, and cluster identifiers from shared logs and screenshots.
3. For visible text, update both entries in [`web/src/messages.js`](web/src/messages.js) and check both locales. Update both READMEs when setup or configuration changes.
4. Run the checks below and record any tests you could not run in the pull request. For storage, mount routing, or permission changes, state which volumes and access modes you tested.

For diagrams, edit the matching `.mmd` in [English](docs/diagrams/en) and [Chinese](docs/diagrams/zh-CN), then regenerate each adjacent PNG. For example: `mmdc -i docs/diagrams/en/mount.mmd -o docs/diagrams/en/mount.png -t neutral -b white -s 2`.

```bash
go test ./...
(cd web && bun install --frozen-lockfile && bun run test && bun run build)
```

## 开发流程

欢迎用中文或英文提交 Issue 和 PR。请遵守[社区行为准则](CODE_OF_CONDUCT.md)；安全问题请依照[安全报告说明](SECURITY.md)私下提交。

1. 按[快速体验](README.zh-CN.md#快速体验)启动模拟界面；涉及 API 时可连接本地 Agent 和网关联调。
2. 保持改动聚焦。报告存储问题时，注明相关 PVC 的策略标签、访问模式，或使用的演示卷。公开日志和截图前，请去掉令牌、私有路径和集群标识。
3. 修改界面文案时，请同步更新 [`web/src/messages.js`](web/src/messages.js) 中的中英文条目，并检查两种语言。启动方式或配置变化请同步更新两版 README。
4. 运行上面的测试命令，在 PR 中注明测试结果和未覆盖项。涉及挂载、访问路由或权限时，说明实际测试过的卷类型和访问模式。

修改流程图时，请同步编辑[中文](docs/diagrams/zh-CN)和[英文](docs/diagrams/en)目录中的 `.mmd` 源文件，再用 Mermaid CLI 重新生成同名 PNG。例如：`mmdc -i docs/diagrams/zh-CN/mount.mmd -o docs/diagrams/zh-CN/mount.png -t neutral -b white -s 2`。
