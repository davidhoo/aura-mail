## 变更说明

请简述本次 PR 解决的问题或新增的功能，如关联 Issue 请注明（例如 `Closes #12`）。

## 变更类型

- [ ] Bug 修复（`fix`）
- [ ] 新功能（`feat`）
- [ ] 界面 / 样式优化（`style`）
- [ ] 文档更新（`docs`）
- [ ] 构建 / CI 调整（`chore` / `ci`）

## 提交前检查清单

- [ ] `go vet ./...` 通过
- [ ] `go test -race -count=1 ./...` 通过
- [ ] `pnpm build` 通过
- [ ] 若修改了 Go 导出方法或结构体，已运行 `pnpm run mygo:generate` 更新 `mygo.ts`
- [ ] 确认未包含任何真实邮箱、企业内网域名、个人姓名、Token 或密钥
- [ ] 遵守项目安全红线（AI 仅限 Draft-Only、纯内网硬隔离不被旁路）
