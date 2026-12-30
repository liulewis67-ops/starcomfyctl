# starcomfyctl · V3.1

Go CLI 与 Agent 调用规范，2026-12-27。当前交付包含技术设计、CLI 契约 1.0、Skill、测试和推理素材。Go CLI 尚待实现。可以直接用 Notebook 手动运行任务。

| 目标 | 入口 |
|---|---|
| 开始开发 | [架构](docs/ARCHITECTURE.md) → [CLI 契约](docs/CLI-CONTRACT.md) → [实施与验收](docs/IMPLEMENTATION.md) |
| 运行 Colab | [部署说明](docs/DEPLOYMENT.md) · [Notebook](notebooks/ComfyUI-Colab.ipynb) |
| 配置工作流 | [依赖索引](docs/WORKFLOWS.md) · [权重清单](models.json) · [配置示例](examples/config.example.toml) |
| 接入 Agent | [SKILL.md](skills/starcomfyctl/SKILL.md) · [自动验收](tests/contract_test.py) |

CLI 行为以契约为准。配置中的 contract = "v2" 仅表示 Drive 请求格式。首版实现完成前，Skill 中的命令仅用于开发验收。模型权重须按需下载。
