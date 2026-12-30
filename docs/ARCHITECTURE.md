# starcomfyctl · V3.1 技术设计与实施指南

**设计基线**　2026-12-27 校订　｜　**状态**　待实现

`starcomfyctl` 是面向开发者和 AI Agent 的 ComfyUI 命令行客户端。项目名、可执行文件、配置目录和 Skill 名统一使用小写 `starcomfyctl`。Windows 可执行文件为 `starcomfyctl.exe`。

本文是开发与验收依据。V3 命令是目标接口，当前可以运行的是 配套 Notebook。文档版本号独立于二进制发布版本。

## 1　部署决策

**将 starcomfyctl 定位为 ComfyUI 原生 API 的 Go 客户端。** Go 程序在用户电脑上运行，负责组织任务、发送请求、记录状态和取回结果。GPU 主机上的 ComfyUI Python 进程负责加载模型、执行节点与调用 PyTorch。只要客户端可以访问该服务，就无须额外部署 FastAPI、Go 守护进程或 Python MCP 中转程序。

| V3.1 决策 | 实施影响 |
|---|---|
| 以原生 HTTP 为主接口 | 先在回环地址打通提交、查询、下载，再接受保护的远程地址 |
| WebSocket 是可选进度通道 | 短进程可提交即退出，后续进程凭任务记录继续查询 |
| Colab Drive 路径 | 使用现有 Notebook，由 Notebook 向同一运行时的 ComfyUI 发 HTTP 请求 |
| 暂缓云端 Go 管理功能 | 不要求 GPU 主机安装 Go SDK，不将 cloud init、cloud run 等命令列入首版 |
| 实施顺序 | 先完成原生 API 客户端，再接 Drive。同一任务仅使用一个后端，连接失败时禁止切换后端重投 |

**对现有用户的影响。** 已有 Colab 和 Drive 的用户继续走第 3.1 节。具备可访问 ComfyUI 端点的用户可直接走第 3.2 节。开发顺序不改变用户的默认 Profile。两个后端沿用同一种本地任务编号格式。

| 需要 | V3 决策 | 理由 |
|---|---|---|
| Antigravity 日常使用 | 一个 Skill 调用 CLI | 模型选择和提示词策略按需读取，命令也能人工复现 |
| 本地实现 | Go Core + Cobra，默认短进程 | CLI 退出后依靠 SQLite 恢复任务，Windows 端免装 Python |
| 计算端 | 保留 ComfyUI 和 Python Notebook | 继续使用已配置的模型、节点、Drive 目录 |
| 范围 | 首版覆盖 12 个预设，支持显式选择 | 先验证路由正确性，再开放自定义参数和批处理 |

## 2　架构与运行边界

```mermaid
flowchart TD
    A[Agent 与 Skill] --> C[starcomfyctl CLI]
    U[终端与脚本] --> C
    C --> G[Go Core]
    M[可选 MCP 适配器] --> G
    G --> J[本机 SQLite]
    G --> H[ComfyUI HTTP 客户端]
    G --> D[Drive 文件交接]
    H -->|HTTP 或 HTTPS| R[本机或远程 ComfyUI]
    R -. 可选进度事件 .-> H
    D --> N[用户确认并运行 Colab Notebook]
    N -->|回环 HTTP| P[Colab 内的 ComfyUI]
```

### 2.1　按部署位置选择路径

| 场景 | Go 运行位置 | 谁发起推理请求 | 网络与执行条件 |
|---|---|---|---|
| 同机 ComfyUI | 本机 | Go 访问 127.0.0.1:8188 | 回环监听即可，无需公网域名 |
| 自有 GPU 主机 | 用户电脑 | Go 访问受保护的远端地址 | 可用私网或 HTTPS 网关。采用同机 Tunnel 时源站仍可只监听回环 |
| 托管 Colab + Drive | 用户电脑 | Notebook 在 Colab 内访问 127.0.0.1:8188 | 同步请求文件，用户确认执行，无需对外开放端口 |
| 未来可选云端执行器 | 获准运行程序的 GPU 主机 | Linux Go 程序调用同机 ComfyUI | 仅在需要统一解释任务文件或写回执时评估。与 Notebook 提交逻辑二选一 |

**回环地址属于发起请求的计算环境。** Windows 上的 localhost 指 Windows 本机。Colab 内的 localhost 指该运行时。两者不会因为挂载同一块 Drive 自动连通。在容器中也需检查网络命名空间。

### 2.2　各组件的职责

- **Skill** 选择模型、准备提示词、说明成本和后续步骤。仅调用 CLI，避免读取密钥或直接操作数据库。
- **Go Core** 校验输入、生成任务计划、分配种子、持久化状态、执行去重。HTTP 路径构建最终 API 图，Drive 路径只写任务文件。
- **ComfyUI 客户端** 用 Go 标准库 net/http 上传、提交和下载。WebSocket 采用独立适配器。API 返回任务编号后，CLI 退出不代表 GPU 停止。
- **ComfyUI Server** 负责校验 API 图、排队、调度节点和产出文件。原生端点不提供本项目的 request_id 去重语义。
- **Colab Notebook** 挂载 Drive、安装运行依赖、启动 Python 服务、读取请求并在运行时内调用原生端点。保留人工确认，避免后台重复提交。

### 2.3　什么时候才增加服务端组件

仅当需要跨用户配额、集中审批、多租户隔离或多机调度时，再评估独立网关。若需求只是读取 Drive 请求和写出可靠结果清单，优先扩展现有 Notebook 协议。以后即使采用预编译的 Linux Go 执行器，也仍需启动 ComfyUI Python 服务。两者通过原生端点通信。

## 3　目标使用体验

以下示例使用 PowerShell。安装后首先运行 `starcomfyctl init`，填写第 4 节配置。所有提交命令只提交一次，等待和取回分别执行。示例中的路径按本机调整。

### 3.1　Colab 日常创作

```powershell
starcomfyctl doctor --profile colab-l4 --json
starcomfyctl workflow list --json
starcomfyctl generate --profile colab-l4 --model krea2 --prompt "黑白铜版画，山口薄雾中一名骑兵，远景仅有一面暗红军旗" --seed 12345 --dry-run --json
$r = starcomfyctl generate --profile colab-l4 --model krea2 --prompt "黑白铜版画，山口薄雾中一名骑兵，远景仅有一面暗红军旗" --seed 12345 --request-id art-001 --json | ConvertFrom-Json
$r.data.job_id
```

看到 `STAGED` 后，把返回的 32 位 job_id 填入 Notebook 第 1 格的 JOB。确认 Drive 文件已同步，核对第 1–2 格参数和模型清单，再按需下载、启动并提交。第 5 格每执行一次都会提交一次。等待超时只重跑第 6 格。成品同步后执行以下命令。

```powershell
starcomfyctl status $r.data.job_id --json
starcomfyctl fetch $r.data.job_id --output ./outputs/art-001 --json
```

`profile use colab-a100` 仅切换默认预设。用户仍需在 Colab 中切卡并确认实际显存。多 Agent 并发时每次传入 `--profile`，避免修改共享默认配置。

### 3.2　原生 API 直连

**先验证服务，再使用 CLI。** 以下两行可直接在已启动本机 ComfyUI 的 Windows PowerShell 中运行，不依赖 V3 二进制。仅用于本机回环，远程地址按第 4 节配置认证。

```powershell
$base = 'http://127.0.0.1:8188'
(Invoke-RestMethod -Uri "$base/system_stats" -TimeoutSec 10).devices
Invoke-RestMethod -Uri "$base/queue" -TimeoutSec 10 | Select-Object queue_running, queue_pending
```

若连接被拒绝，先在 GPU 主机上检查服务与监听地址。若源站正常、远端返回登录页，检查网关与鉴权。设备接口返回 JSON 仅证明网络可达，模型仍需单独验证。

**以下为 V3.1 目标命令**，使用独立 GPU 主机。若服务就在本机，可将 remote 改为 local。

```powershell
starcomfyctl doctor --profile remote --json
starcomfyctl generate --profile remote --model krea2 --image ./assets/ink.png --image ./assets/light.png --prompt "山脊上骑兵的剪影，侧逆光" --request-id art-002 --json
starcomfyctl edit --profile remote --image ./assets/poster.png --prompt "把标题替换为经略时代，保持构图" --request-id edit-001 --json
$v = starcomfyctl video --profile remote --image ./assets/hero.png --prompt "镜头缓慢推进，旗帜随风摆动" --request-id shot-001 --json | ConvertFrom-Json
starcomfyctl wait $v.data.job_id --timeout 300s --json
starcomfyctl fetch $v.data.job_id --output ./outputs/shot-001 --json
```

示例中的三次提交各自独立。实际串联时，先确认上一阶段的输出，再将选定文件放入允许的输入目录。禁止将 HTTP 超时当作重新生成的理由。

## 4　配置与安装约定

Windows 默认配置文件为 `%APPDATA%/starcomfyctl/config.toml`，本机数据库为 `%LOCALAPPDATA%/starcomfyctl/jobs.db`。Linux 和 macOS 按用户配置目录与本地应用数据目录分开存储。数据库放本机，避免 Drive 同步 SQLite 的 WAL 和锁文件。

```toml
schema_version = 1

[defaults]
profile = "colab-l4"
generate = "krea2"
edit = "qwen"
video = "wan22"

[paths]
workspace = "D:/AI/CreativeStudio"
inputs = ["assets"]
outputs = "outputs"
workflows = "workflows"

[profiles.colab-l4]
backend = "drive"
gpu = "l4"
hub = "G:/My Drive/ComfyUI_Hub"
contract = "v2"

[profiles.colab-a100]
backend = "drive"
gpu = "a100"
hub = "G:/My Drive/ComfyUI_Hub"
contract = "v2"

[profiles.local]
backend = "http"
gpu = "auto"
url = "http://127.0.0.1:8188"

[profiles.remote]
backend = "http"
gpu = "auto"
url = "https://comfy.example.com"
auth = "cloudflare"
client_id_env = "CF_CLIENT_ID"
client_secret_env = "CF_CLIENT_SECRET"

[limits]
max_image_bytes = 20971520
max_image_pixels = 25000000
poll_interval = "5s"
http_timeout = "90s"
```

- `init` 只创建缺失配置和目录，保留现有文件。内置 12 套图通过 go:embed 发布。用户目录中同名图不允许静默覆盖内置图。
- Profile 优先级为命令行、STARCOMFYCTL_PROFILE、配置默认值。历史任务使用提交时保存的后端和地址标识。地址变化时要求显式确认重新绑定。凭据按当前密钥引用获取。
- 示例相对路径以 workspace 为准。允许输入限配置根目录内的 PNG、JPEG、WebP。解析盘符、符号链接、目录联接和真实父目录后再检查边界。输出路径必须落在 outputs 下。
- 密钥值不写 TOML、数据库、日志、提示词或共享目录。
- HTTP 远程端使用 Cloudflare Access 时每次发送 CF-Access-Client-Id、CF-Access-Client-Secret。遇登录跳转立即报错。Tunnel Token 留在 GPU 主机。网页端使用邮箱策略，API 用 Service Auth。未认证访问不得返回设备 JSON。

## 5　工作流路由与模型

按“动作 → 模型 → 图片数量 → GPU 预设”选择唯一工作流。指定 `submit --workflow` 可跳过模型推断，仍需校验输入数量和设备条件。自动识别只在 HTTP 开启。首版识别 L4 和 A100，A100 总显存至少 70 GiB 才默认使用高配图，其他 A100 返回 GPU_SELECTION_REQUIRED，用户可显式指定低配 Profile。该阈值是保守的路由策略，不保证能完成推理。其他硬件要求显式选择。任何自动降档或换模型都需在实际提交前让用户知晓。

| 动作与模型 | 图片 | L4 预设 | A100 预设 | 起始参数 |
|---|---:|---|---|---|
| generate / krea2 | 0 | krea2_gen_l4 | krea2_gen_a100 | Turbo FP8 1024² / BF16 2048²，8 步 |
| generate / krea2 | 1–3 | krea2_style_l4 | krea2_style_a100 | 同上，附加 Style Reference LoRA |
| generate / flux | 0 | flux_gen_l4 | flux_gen_a100 | Klein 蒸馏 INT8 16 步 / Base BF16 50 步 |
| edit / qwen | 1 | qwen_edit_l4 | qwen_edit_a100 | 2511 FP8 mixed + Lightning 4 步 / BF16 40 步 |
| video / wan22 | 0 | wan22_t2v_l4 | wan22_t2v_a100 | 5B TI2V / 14B T2V |
| video / wan22 | 1 | wan22_i2v_l4 | wan22_i2v_a100 | 5B TI2V / 14B I2V |

**Krea 2** 用于探索画风，默认不启用负向提示词。多图顺序严格按重复出现的 --image 参数，新增 LoadImage 接到 image2、image3。不要承诺身份一致或分图权重。修改分辨率时同步 EmptyLatentImage 与 ModelSamplingFlux。

**FLUX、Qwen** 分别承担文字描述生成与已有素材编辑。FLUX 需先核实权重访问权限。Qwen 输出须逐字复核，正式海报可另做文字排版。权重及 LoRA 的许可按各自模型卡核实。

**Wan** 两档默认 832×480。L4 用 25 帧、24 fps。A100 用 49 帧、16 fps，高噪 FP16 和低噪 FP8 分两段执行，总计 20 步。第二段关闭加噪，不能再次写入起始随机噪声。T2V 与 I2V 的 14B 专家权重不同。增加帧数时遵守 4n+1，先验证短片，再调整到 81 帧。Drive 不接受命令行帧数覆盖。

### 工作流加载约定

1. 复用 项目根目录的 workflows/*.json 与 models.json。前者是 API 图，后者按预设映射模型相对路径和下载 URL。发布时生成内置索引并记录文件摘要。
2. 检查 class_type、inputs、引用存在性、环路、保存节点及模型清单。拒绝将包含 nodes 数组的画布 JSON 当作 API 图。HTTP 再通过 /object_info 核对节点与枚举。
3. 首选显式映射，其次读取 PROMPT、NEG 和 IMAGE_1 等标题。仅有唯一可识别文本时才允许推断。输入是上游连接时保留连接，提示改标源节点。
4. 每个任务复制原图后注入值。种子缺省或 -1 时生成一次并持久化，0 为有效值，允许范围 0 至 2⁵³−1。兼容 seed、noise_seed，跳过 add_noise=disable。
5. HTTP 自定义图需在可信目录中显式选择。Drive 只能提交 Notebook 内置预设。拒绝不能生效的参数，不能静默忽略。独立主机使用 scripts/fetch_models.py，首版 Go CLI 不自动下载大权重。

## 6　CLI 与机器接口契约

完整定义见 [CLI-CONTRACT.md](CLI-CONTRACT.md)。命令、参数、状态、退出码和副作用以契约 1.0 为准。CLI 和 Skill 共用 schema_version=1。下列约定直接影响模块设计。

- 只有正式提交拥有创建任务和发送推理请求的权限。dry-run 不占用编号、不分配实际随机种子。
- 新任务显式选择 Profile。历史命令只用本地 job_id，按任务快照恢复后端。
- 同一 request_id 重复提交同一意图时只返回既有记录。主动生成新版本使用新编号。
- 只有 HTTP 提交后才可能获得远端 prompt_id。Drive 协议中没有等价的远端编号。
- JSON 模式不弹出提示。解析退出码、ok、status、next_action 后再决定后续操作。

## 7　任务状态、去重与断点恢复

### 7.1　两条路径的状态证据

| 状态 | 如何判定 | 下一步 |
|---|---|---|
| PREPARED | 本地记录和任务计划已提交到数据库 | 开始发布或上传 |
| SUBMITTING | 已取得提交权，正准备发送有副作用的请求 | 其他进程只允许查询 |
| STAGED | Drive 请求已在本机写完 | 等云端同步并由用户执行 |
| ACCEPTED | HTTP 返回有效 prompt_id | 查 history 与 queue |
| PENDING / RUNNING | 远端队列明确包含任务 | 继续有界轮询 |
| COMPLETED | HTTP 历史确认成功 | 有成品时执行 fetch，空成品按 NO_OUTPUT 处理 |
| AVAILABLE | Drive 发现可读取的稳定成品 | 复制当前可见结果，不能断言全部同步完毕 |
| FAILED | 明确拒绝或执行失败 | 记录原因 |
| UNKNOWN | 发送后失联、已接单但历史与队列均无记录等 | 核对队列、历史和成品，禁止自动重投 |

取回状态独立保存为每个文件的本地记录。Drive 目录暂空仍为 STAGED。若 HTTP 历史成功但没有正式媒体，返回 NO_OUTPUT 警告，避免无限轮询。wait 对 STAGED 直接返回人工步骤，除非显式指定 --wait-for-output。

### 7.2　SQLite 最小数据模型

| 表 | 关键字段与约束 |
|---|---|
| jobs | job_id 主键，request_id 唯一，intent_hash，plan_hash，profile_snapshot，backend，workflow，seed，remote_id，client_id，status，created_at，updated_at |
| events | job_id、序号、时间、旧状态、新状态、脱敏原因。按任务和序号唯一 |
| artifacts | job_id、远端定位、字节数、SHA-256、本地路径、取回时间。按任务及远端定位唯一 |
| migrations | schema_version、应用时间 |

- 所有 ID 以文本存储。job_id 由 16 个随机字节编码为 32 位小写十六进制，可直接填入 Notebook 的 JOB。HTTP prompt_id 单独保存。Profile 快照去掉密钥。
- Agent 为同一创作意图生成并持续复用 request_id。CLI 在未提供时生成并回显，调用者没有复用它时不承诺跨调用去重。intent_hash 覆盖用户指定参数、目标环境、有序图片内容摘要和提示词，自动种子使用固定占位符。plan_hash 再加入实际种子、工作流摘要及最终参数。
- 事务插入唯一请求。重复 ID 且意图一致时返回已有任务，新随机种子不能覆盖旧值。相同 ID 对应不同意图时返回 REQUEST_CONFLICT。以条件更新争取提交权，网络 I/O 放在事务之外。
- 进程若在 SUBMITTING 中退出，先检查原请求目录或服务端记录。网络边界无法保证严格仅执行一次。没有充分证据时标记 UNKNOWN，保留任务供人工核对。
- 默认本机仅保存摘要和必要元数据。远端工作流及 Drive 请求仍含提示词和素材，不应共享整个 Hub。结果使用临时文件、大小或媒体校验、同目录原子改名。重名异内容不得覆盖。

## 8　后端协议

### 8.1　Drive

路径固定为 Hub 下的 inbox/<job_id>/ 和 output/<job_id>/。按参考图顺序生成 input.png、input2.png、input3.png，处理 EXIF 方向并转为 RGB PNG。最后以临时文件改名发布 request.json。Drive 不保证同步顺序，Notebook 执行前仍要核对所有文件可读。

```json
{
  "image_count": 2,
  "workflow": "krea2_style_l4",
  "prompt": "山脊骑兵，侧逆光，铜版画排线",
  "negative": "",
  "seed": 12345
}
```

读取 output 下的当前任务目录，过滤临时文件和非媒体文件。两次观察大小稳定并能成功读取后才报告 AVAILABLE。Drive 不提供可靠的失败或完成回执。后续新增带协议版本的 result.json，用文件清单、摘要和错误信息解决该限制。旧 Notebook 继续采用当前规则。

### 8.2　ComfyUI 原生 HTTP

以下针对自托管 ComfyUI。Profile URL 表示服务源地址，不含 /prompt 或 /api 后缀。统一使用根路径路由，不对不同前缀自动重复提交。第一版不假定第三方托管平台兼容这些接口。

| 顺序 | 接口 | 约定 |
|---|---|---|
| 1 | GET /system_stats、GET /object_info | 校验设备和模型，按服务地址短时缓存，禁止原始大响应直接进入 Agent 上下文 |
| 2 | POST /upload/image | 参考图使用唯一文件名，保存服务端实际返回的 subfolder 与 name |
| 3 | POST /prompt | 提交含 prompt 与 client_id 的 JSON，先保存本地提交意图，成功后立即保存 prompt_id |
| 4 | GET /history/{prompt_id}、GET /queue | 先查历史，再按 ID 匹配运行和等待队列，提取必要字段 |
| 5 | GET /view | 仅取正式 output，兼容 images、gifs、videos，使用 URL 参数编码及流式写入 |

只读查询可采用有限退避。对 POST /prompt 禁用透明重试。返回 HTML、跨域重定向或 401/403 时提示检查 Access。日志不得包含认证头、长提示词或整张 API 图。处理文件名时禁止绝对路径、父目录跳转和远端指定本地目标。

### 8.3　请求、进度与结果关联

```mermaid
sequenceDiagram
    participant CLI as 本机 CLI
    participant DB as 本机 SQLite
    participant API as ComfyUI
    CLI->>DB: 保存 job_id 与 client_id
    opt 当前进程需要实时进度
        CLI->>API: 连接 /ws?clientId=UUID
    end
    opt 有参考图
        CLI->>API: POST /upload/image
        API-->>CLI: 返回实际文件名与子目录
    end
    CLI->>API: POST /prompt
    API-->>CLI: prompt_id 或校验错误
    CLI->>DB: 保存接单结果
    opt 保持连接
        API-->>CLI: 进度或执行事件
    end
    CLI->>API: GET /history/{prompt_id}
    API-->>CLI: 终态与输出引用
    CLI->>API: GET /view
    CLI->>DB: 保存校验后的本地文件记录
```

| 字段 | 来源与用途 |
|---|---|
| request_id | 调用者提供的创作意图编号，供本机去重 |
| job_id | CLI 分配的持久化主键，也用作 Drive JOB |
| client_id | 每个 HTTP 任务生成独立 UUID。POST 请求体用 client_id，WebSocket 查询参数用 clientId |
| prompt_id | ComfyUI 接单后返回，保存到 remote_id，用于队列、历史和事件关联 |

**提交规则。** POST /prompt 的 prompt 字段是完整 API 图对象，不能传自然语言字符串、文件路径或带画布坐标的 nodes 数组。提示词在上传前写入相应节点。上传使用 multipart/form-data 的 image 字段。收到校验错误时保留脱敏后的 error、node_errors 和节点编号。成功响应缺少 prompt_id 时按结果不明处理。

**可选进度。** 首版 status、wait 仅依赖 HTTP。后续可增加提交参数 --watch，先连 /ws，再用相同标识提交。按 prompt_id 过滤事件。progress 表示节点内进度，不能直接当作整项任务完成率。execution_success、execution_error 或 execution_interrupted 触发历史核对。二进制预览默认丢弃。网关必须允许 WebSocket 升级，并在远程握手时使用与 HTTP 一致的认证策略。

**断线恢复。** WebSocket 断开、错过事件或客户端重启时，先查历史，再查队列。两个查询之间可能刚好完成，空结果需要短暂退避后再查历史。仍无法确认时进入 UNKNOWN。没有实时通道时不承诺实时百分比。任何观察失败均不得触发再次提交。

**控制操作。** /interrupt 和 /free 可能影响其他任务或共享模型。首版不向 Agent 默认开放，也不将 Ctrl+C 映射为远端中断。后续引入取消前必须核对服务版本、目标任务和控制范围。

### 8.4　Go 内部接口草案

下列签名描述模块边界，类型由实现阶段定义。通用 Backend 只暴露两条路径共有的操作。ComfyClient 专门处理服务端协议。事件订阅作为独立可选能力，Drive 无须模拟设备查询或 GPU 队列。

```go
type Backend interface {
    Submit(ctx context.Context, plan Plan) (Receipt, error)
    Status(ctx context.Context, job Job) (Observation, error)
    Fetch(ctx context.Context, job Job, dst string) ([]Artifact, error)
}

type ComfyClient interface {
    SystemStats(ctx context.Context) (Stats, error)
    ObjectInfo(ctx context.Context) (NodeCatalog, error)
    UploadImage(ctx context.Context, file ImageInput) (ImageRef, error)
    SubmitPrompt(ctx context.Context, clientID string, graph Graph) (Ack, error)
    History(ctx context.Context, promptID string) (HistoryEntry, bool, error)
    Queue(ctx context.Context) (QueueSnapshot, error)
    Download(ctx context.Context, ref OutputRef, dst io.Writer) error
}

type EventSource interface {
    Subscribe(ctx context.Context, clientID string) (<-chan Event, error)
}
```

HTTP 适配器负责组合 History 与 Queue，核心层统一解释状态。History 的布尔值只表达是否找到该任务，网络失败单独返回 error。订阅使用 context 控制生命周期，关闭通道后恢复 HTTP 查询。下载通过 io.Writer 写入临时文件，校验成功后再发布。

## 9　Antigravity Skill 与 MCP

完整的 [SKILL.md](../skills/starcomfyctl/SKILL.md) 提供 Agent 调用规范。CLI 通过契约验收后，复制到工作区 .agents/skills/starcomfyctl/SKILL.md。默认只启用一种提交入口。后续 MCP 适配器直接调用 Go Core，无须通过 shell 解析命令。

## 10　实现计划与验收

### 包结构

| 目录 | 职责 |
|---|---|
| cmd/starcomfyctl | 进程入口与退出码 |
| internal/cli、internal/app | Cobra 参数解析、用例调度、JSON 输出 |
| internal/workflow、internal/catalog | 图解析、预设选择、内置清单和输入注入 |
| internal/comfyapi | 原生 HTTP 客户端、响应解析和可选事件订阅 |
| internal/backend/drive、internal/backend/httpapi | 两种后端及各自能力声明 |
| internal/store、internal/config | SQLite 迁移、事务、配置、密钥引用 |
| internal/media | 文件边界、格式校验、方向处理和流式写入 |
| internal/mcp | 后续协议适配 |
| skills/starcomfyctl、testdata | 可分发 Skill、契约样本与模拟响应 |

建议选用 Cobra、标准库 net/http 与 encoding/json、TOML 解析库、database/sql 与 modernc.org/sqlite。锁定依赖版本并验证 Windows amd64 构建。Go 标准图像库之外补齐 WebP 解码与 EXIF 方向处理。发布物包含单文件 CLI、可选 Skill、使用指南、校验和及版本信息。

### 分期交付

| 阶段 | 工作内容 | 退出条件 |
|---|---|---|
| P0.1 | 导入 图与清单，定义 CLI、配置、路由和 dry-run | 12 套预设及 16 种输入组合校验通过 |
| P0.2 | SQLite、原生 HTTP、Access、错误恢复、文件下载 | 模拟服务覆盖异常路径，真实 GPU 完成单图和短视频 |
| P0.3 | Drive 发布与取回、Notebook 联调 | 一张生成图和一组多图参考完成真实 Drive 往返 |
| P0.4 | Antigravity Skill、Windows 打包与验证 | 无本机 Python 环境可运行 CLI，Agent 完成首次提交与跨会话恢复 |
| P1 | WebSocket 实时进度、受控尺寸与帧数覆盖、批处理、Drive 回执、运行统计 | 后端明确声明支持的能力，单任务失败不导致整批重投 |
| P2 | Go MCP 适配、跨平台分发 | CLI 和 MCP 对同一请求得到一致计划和任务记录 |

### 发布前检查表

- [ ] 导入 工作流时保留原文件，逐一核对 models.json。12 个基础组合加两档 Krea 风格的双图和三图共 16 种。
- [ ] 多图顺序不变，Qwen 单图限制生效，Krea 负向参数被拒绝，Wan 第二段保持禁噪。
- [ ] 并发重复提交同一 request-id，模拟服务最多收到一次 POST /prompt。模拟断网、进程退出和数据库锁竞争。
- [ ] 对 302、403、HTML 登录页、模型缺失、队列消失、磁盘不足和无成品历史分别返回明确结果。
- [ ] Windows 中文路径、空格、目录联接、超大图与恶意文件名均有测试。日志与 JSON 输出无凭据。
- [ ] A100 的 2048² 和长帧实测单独记录卡型、可用显存、工作流摘要、时长、成功率与费用。未经验证不得承诺速度或显存上限。
- [ ] 仅启动 ComfyUI 时，CLI 可完成 HTTP 全流程，GPU 主机无需额外 Go、FastAPI 或 MCP 进程。
- [ ] Drive 模式不从 Windows 请求 Colab 回环地址，未运行 Notebook 时只显示 STAGED。
- [ ] P1 进度验收覆盖两个任务并行、错过终态、无预览、网关拒绝升级与断线回退。任何情况下不得重复 POST /prompt。

## 11　参考与核验范围

- [Antigravity Skills](https://antigravity.google/docs/skills/?tab=ide) · [Antigravity MCP](https://antigravity.google/docs/mcp/?tab=ide) · [Playwright 对 CLI 与 MCP 的讨论](https://github.com/microsoft/playwright-mcp)
- [原生路由说明](https://docs.comfy.org/development/comfyui-server/comms_routes) · [WebSocket 消息说明](https://docs.comfy.org/development/comfyui-server/comms_messages)
- [ComfyUI 服务端](https://github.com/Comfy-Org/ComfyUI/blob/master/server.py) · [官方工作流仓库](https://github.com/Comfy-Org/workflow_templates) · [Colab 使用限制](https://research.google.com/colaboratory/faq.html) · [Cloudflare 服务令牌](https://developers.cloudflare.com/cloudflare-one/access-controls/service-credentials/service-tokens/)

本文已依据随包文件核对预设名称和 Drive 请求字段，并对照 ComfyUI 服务端路由与事件文档。设计中的 CLI、SQLite、Skill 与 Go MCP 适配器尚未发布，验收清单记录的是后续必须验证的行为。
