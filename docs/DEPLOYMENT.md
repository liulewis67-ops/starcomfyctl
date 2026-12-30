# 部署与试跑

## Colab 手动生成

1. 将 [ComfyUI-Colab.ipynb](../notebooks/ComfyUI-Colab.ipynb) 上传到 [Colab](https://colab.research.google.com/)。第 1 格挂载 Drive，JOB 留空，默认 krea2_gen_l4。首次测试保留陶杯提示词和固定种子。
2. CPU 阶段执行第 1–3 格。模型按所选预设下载并保存在 MyDrive/ComfyUI_Hub/models。临时盘至少留出最大单个权重及系统空间。FLUX 需要先确认仓库访问权限并在 Colab Secrets 配置只读 HF_TOKEN。
3. 切换 GPU 后从第 1 格重新运行到第 4 格，检查显卡与空闲显存。第 4 格创建模型目录链接，并启动仅监听 127.0.0.1:8188 的 ComfyUI。Drive 读取缓慢时先查看 /content/comfy.log。
4. 第 5 格只执行一次，记录 prompt_id 和输出目录。第 6 格仅查询，可以重复执行。确认 Drive 中的成品可打开后断开并删除运行时。失败时先核对日志和历史，避免重复消耗算力。
5. 风格参考使用 krea2_style_l4，将 style_count 设为 1–3，每次上传一张。Krea 保持 negative 为空。Qwen 编辑和 Wan 图生视频使用一张原图。预设清单见[工作流索引](WORKFLOWS.md)。

Notebook 内嵌图与清单。修改仓库中的工作流后需同步内嵌数据，再运行 python tests/check_assets.py。CLI 就绪后也可将 STAGED 任务返回的 32 位 job_id 填入 JOB，确认 inbox 已完整同步再执行。Drive 请求只表达待执行任务。

## 独立 ComfyUI 主机

准备适配 GPU 的 Python、PyTorch 和 [ComfyUI](https://github.com/Comfy-Org/ComfyUI)。在主机上使用已安装 huggingface_hub 的环境，从本项目根目录执行以下示例。下载脚本使用 HF 缓存并复制文件，预留额外磁盘空间。已存在的权重会跳过，须自行核实完整性。

```bash
python scripts/fetch_models.py krea2_gen_l4 "$HOME/ComfyUI/models"
cd "$HOME/ComfyUI"
python main.py --listen 127.0.0.1 --port 8188
```

另开终端请求 curl -fsS http://127.0.0.1:8188/system_stats。异地接入可在独立主机上配置 Cloudflare Tunnel，源站保持回环监听。先对整个域名配置 Access，浏览器允许指定邮箱，程序通过 Service Auth 策略验证专用令牌。匿名访问不得返回设备信息。Tunnel Token 留在主机，客户端密钥由环境变量注入。不要把密钥写进仓库。

## CLI 验收后

复制 [配置示例](../examples/config.example.toml)，设置工作区、输入和输出目录、Hub 或服务地址。先运行 version、doctor 和预检，再启用 [Skill](../skills/starcomfyctl/SKILL.md)。遇到提交响应丢失时按原 request_id 查询，避免切换后端重复提交。
