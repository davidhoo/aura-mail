# 参与贡献（Contributing Guide）

欢迎为 **Aura Mail** 提交 Bug 报告、功能建议或 Pull Request！在开始修改代码前，请先阅读 [AGENTS.md](./AGENTS.md) 与 [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md)。

## 开发环境要求

- **操作系统**：macOS 14+（推荐 Apple Silicon，同时支持 Intel Mac）
- **Go**：1.27+（见 `go.mod`）
- **Node.js**：22+
- **包管理器**：请统一使用 **`pnpm`**（禁止使用 `npm` 或 `yarn`）

## 本地开发流程

```bash
# 1. 安装前端依赖
pnpm install

# 2. 启动桌面端热更新开发模式（Go 后端 + Vite 前端）
pnpm dev

# 若修改了 Go 侧暴露给前端的结构体或方法，重新生成 TypeScript 绑定：
pnpm run mygo:generate
```

## 提交前校验

请确保以下校验均以 0 报错通过：

```bash
go vet ./...
go test -race -count=1 ./...
pnpm build
```

如需验证桌面 `.app` 打包：

```bash
pnpm run mygo:build
```

## 编码与提交规范

- **语言要求**：文档、代码注释与 Commit Message 默认使用简体中文（代码标识符保留英文）。
- **Commit Message 风格**：`<type>(<scope>): <简明中文说明>`，例如：
  - `feat(ai): 支持自定义决策模型超时配置`
  - `fix(eas): 修复特定网关下附件下载重试边界`
  - `docs(readme): 补充本地构建与代码签名说明`
- **不可破坏的产品与安全红线**：
  - 严禁 AI 自动对外发送或删除邮件；
  - 严禁绕过纯内网隔离网络层校验；
  - 严禁将任何个人邮箱、企业内网地址、真实同事姓名或测试凭据写入代码与单测。
