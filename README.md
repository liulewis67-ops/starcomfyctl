# starcomfyctl · V3.1

Go CLI 与 Agent 调用规范，2026-12-27。当前交付包含 Go CLI、技术设计、CLI 契约 1.0、Skill、测试和推理素材，可直接从 Releases 下载预编译二进制或使用 Notebook 手动运行任务。

| 目标 | 入口 |
|---|---|
| 下载预编译二进制 | [GitHub Releases](https://github.com/liulewis67-ops/starcomfyctl/releases/latest)（无需 Go 环境，支持 Windows / macOS / Linux） |
| 开始开发 | [架构](docs/ARCHITECTURE.md) → [CLI 契约](docs/CLI-CONTRACT.md) → [实施与验收](docs/IMPLEMENTATION.md) |
| 运行 Colab | [部署说明](docs/DEPLOYMENT.md) · [Notebook](notebooks/ComfyUI-Colab.ipynb) |
| 配置工作流 | [依赖索引](docs/WORKFLOWS.md) · [权重清单](models.json) · [配置示例](examples/config.example.toml) |
| 接入 Agent | [SKILL.md](skills/starcomfyctl/SKILL.md) · [自动验收](tests/contract_test.py) |

CLI 行为以契约为准。配置中的 contract = "v2" 仅表示 Drive 请求格式。模型权重须按需下载。本项目采用 [Apache License 2.0](LICENSE) 开源协议。
