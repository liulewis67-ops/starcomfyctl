# starcomfyctl CLI 契约 1.0

面向 Go 开发、Agent 集成、测试及代码审查

## 1　效力与交付布局

本规范冻结首版公开接口。本文位于 docs/CLI-CONTRACT.md，Skill 位于 skills/starcomfyctl/SKILL.md（分发到 Antigravity 工作区时同步至 .agents/skills/starcomfyctl/SKILL.md），契约测试位于 tests/contract_test.py。Skill 本身无运行脚本依赖，测试不随 Skill 自动执行。

- CLI 行为以本规范为准，[ARCHITECTURE.md](ARCHITECTURE.md) 定义架构和部署，SKILL.md 指导 Agent 使用。冲突时先修订契约再实现，禁止靠修改 Skill 绕过失败。
- “必须”是发布条件。“建议”允许在记录原因后调整。版本号分别维护，CLI 契约（1.0）、JSON schema_version（整数 1）与二进制发布 SemVer 互相独立。
- 本规范明确空成品、重复 ID、输出目录、错误分支与等待行为，并提供 jobs list --request-id 用于响应丢失后的本地定位。HTTP 或 Drive 已发布的任务绝不自动跨后端重投。
- 首版不开放 --watch、--frames、--fps、--width、--height、--steps、--cfg、--force、批量、取消、显存清理、云端守护或 mcp serve。未来新增能力须更新契约及配套验收。不得解析后无声忽略。

## 2　语法和配置

```text
starcomfyctl [GLOBAL] COMMAND [SUBCOMMAND] [POSITIONAL] [OPTIONS]
GLOBAL = [--config PATH] [--profile NAME] [--json] [--no-input]
```

1. 支持全局选项在子命令前后出现。长选项支持 --key value 与 --key=value。仅 --image 可重复，保留出现顺序。布尔标志仅按出现与否解析。参数名、命令名和枚举区分大小写。未知选项、缺值、多余位置参数、重复标量及无效组合退出 2，error.code 为 INVALID_ARGUMENT。先完成语法和互斥校验，再读取文件。禁用缩写、模糊执行和自动纠错。
2. --help 或 -h 只输出人类帮助，退出 0，不接入后端。帮助与 --json 同用返回 2。机器能力发现用 version、workflow list、workflow inspect。仅有 --json 或无子命令属于参数错误。解析失败也需识别 argv 中独立的 --json 标志。
3. --json 包含 --no-input。禁止 TTY 提示、颜色、进度条与更新检查。机器调用 stdout 恰好一行 UTF-8 JSON，以 LF 结束，无 BOM。stderr 可为空或含脱敏诊断，不改变返回结构。非 JSON 文本可演进，退出码及副作用一致。
4. --config 指向 TOML，配置文件本身相对当前进程目录。默认 Windows 为 %APPDATA%/starcomfyctl/config.toml，本地库为 %LOCALAPPDATA%/starcomfyctl/jobs.db。其他平台采用用户配置和本地状态目录。为隔离测试与多个工作区，新增可选绝对路径环境变量 STARCOMFYCTL_HOME，设置后默认文件为其下 config.toml 和 jobs.db。--config 只覆盖配置文件位置。禁止把 SQLite 放在 Drive 同步目录。
5. Profile 策略为显式 --profile、STARCOMFYCTL_PROFILE、defaults.profile。未定义的名称报 PROFILE_NOT_FOUND。旧任务只使用入库时冻结的 Profile、后端类型与目标标识，密钥按当前引用读取。目标被修改时拒绝访问并返回 TARGET_CHANGED。历史命令不接受 --profile，避免误以为能迁移任务。版本、初始化、profile list/use 也不接受该选项。
6. 除 init、version、帮助，命令需要配置。version 无需文件或网络。init 仅创建缺失配置及本地必需目录，已存在则保留，不写凭据，不创建远端目录。profile use 仅原子更新 defaults.profile，保留其他值。并发写配置需互斥。
7. --profile 等名称采用字母数字起始的 ASCII 字母、数字、连字符或下划线，1–64 字符。工作流名同规则，最长 128，禁止路径和 .json 扩展。request_id 区分大小写，匹配 ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$。job_id 匹配 ^[0-9a-f]{32}$，格式错误退出 2，格式正确但不存在退出 9。
8. 路径相对 paths.workspace，配置中的 workspace 和 hub 必须是绝对路径。inputs、outputs、workflows 可相对 workspace。所有相对位置按同一规则解析，不能从当前 shell 目录猜测。

### 最小配置样例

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

[profiles.remote]
backend = "http"
gpu = "auto"
url = "https://comfy.example.com"
auth = "cloudflare"
client_id_env = "CF_CLIENT_ID"
client_secret_env = "CF_CLIENT_SECRET"
```

其他配置约定见 [ARCHITECTURE.md](ARCHITECTURE.md)。轮询间隔默认 5s，HTTP 单次请求超时 90s。命令总截止时间优先于单次请求。配置中的认证项只允许凭据引用，不在输出中回显。HTTP 明文仅限回环，远程必须用 HTTPS 并校验证书。拒绝携带用户信息、查询串、片段的服务地址。禁止带凭据跟随重定向。

## 3　完整 P0 命令表

大写单词为占位符。各行 data 列列出最小必填集合，含义见第 5 节。未列出的位置参数或专属选项必须拒绝。

| 命令及专属参数 | 作用与副作用 | 成功 data |
|---|---|---|
| version | 本地只读 | name、version、contract_version |
| init | 幂等创建本地文件 | config_path、created 布尔值 |
| doctor | 只读检查选定环境，不能触发推理 | profile、backend、checks |
| profile list | 本地只读 | current、items |
| profile show | 显示选中环境，不含凭据 | Profile |
| profile use NAME | 设置用户默认值，环境变量仍优先 | previous、current，均为配置默认值 |
| workflow list | 列出本地内置及可见自定义图，不按显卡隐藏其他档 | items 为 Workflow 数组 |
| workflow inspect NAME | 读取本地定义 | Workflow 加 models 字符串数组 |
| workflow validate [NAME] | 校验指定或全部可见图，HTTP 可读远端元数据 | checked 整数、scope 为 local 或 remote |
| generate [--model MODEL] S | 艺术、参考风格或 FLUX 生图 | Plan 或 Job |
| edit [--model qwen] S | 单图编辑 | Plan 或 Job |
| video [--model wan22] S | 文生视频或图生视频 | Plan 或 Job |
| submit --workflow NAME S | 指定唯一工作流，拒绝 --model | Plan 或 Job |
| jobs list [--request-id RID] [--limit N] | 本地历史，N 默认 20，范围 1–100，按 created_at、job_id 降序。精确查找无匹配返回空数组 | items 为 Job 数组 |
| jobs show ID | 本地快照，不请求网络 | Job |
| status ID | 核对一次原后端，可更新本地记录 | Job |
| wait ID [--timeout D] [--wait-for-output] | 有界查询，不提交。D 默认 120s，限 1–3600 秒的正整数加 s。--wait-for-output 仅限 Drive | Job |
| fetch ID [--output DIR] | 先核对状态，再取回所有当前正式成品 | job_id、status、artifacts |

--profile 只适用于 doctor、profile show、workflow 各子命令及四种提交命令。profile list 的 current 反映环境变量覆盖后的有效默认值。doctor 缺一项必需能力返回对应错误，error.details.checks 可供诊断。Drive 的通过只表明本机 Hub 可用。workflow validate 没有 NAME 时校验全部可见图的本地结构，scope=local，不因远端未安装所有模型而失败。给定 NAME 且 HTTP 时检查 /object_info，scope=remote。

### S 的定义

```text
S = (--prompt TEXT | --prompt-file PATH)
    [--image PATH]... [--negative TEXT] [--seed INT]
    [--request-id RID] [--dry-run]
```

| 参数 | 必须实现的约束 |
|---|---|
| --prompt、--prompt-file | 恰好一个。文件为受信任输入目录内的 UTF-8 普通文件，最多 64 KiB。允许文件开头 BOM，去除 BOM 后验证。直接文本也限 64 KiB。拒绝空白或 NUL，保留其余原文与换行 |
| --image | 一次一个本地文件。解析真实路径，拒绝越界、非普通文件、网址与 remote: 名称。PNG、JPEG、WebP 以内容识别，每张 ≤20 MiB、≤2500 万像素，先读尺寸后解码。图像次序影响任务身份 |
| --negative | 用户显式指定才覆盖负向文本，空串表示清空。无负向节点时拒绝该参数。Drive 省略时写空串，内置图与 HTTP 默认负向保持一致 |
| --seed | 十进制整数，0 有效，上限 9007199254740991。缺省或 -1 为自动。正式提交只分配一次。无种子节点的自定义图不得接收显式种子 |
| --request-id | Agent 正式提交必须传入。面向人工保留省略能力，CLI 生成并回显。预检传入也不占用 ID |
| --dry-run | 只读解析、校验和选图，不创建任务、分配正式种子、上传、发布、生成文件或修改默认值。允许只读探测。自动种子以 null 表示 |

## 4　路由与运行时边界

| 动作 | 模型 | 图数 | L4 | A100 |
|---|---|---:|---|---|
| generate | krea2 | 0 | krea2_gen_l4 | krea2_gen_a100 |
| generate | krea2 | 1–3 | krea2_style_l4 | krea2_style_a100 |
| generate | flux | 0 | flux_gen_l4 | flux_gen_a100 |
| edit | qwen | 1 | qwen_edit_l4 | qwen_edit_a100 |
| video | wan22 | 0 | wan22_t2v_l4 | wan22_t2v_a100 |
| video | wan22 | 1 | wan22_i2v_l4 | wan22_i2v_a100 |

1. 模型优先级为参数、对应 defaults 字段、内置默认 krea2 / qwen / wan22。模型与动作不匹配或图数越界退出 2。设备不兼容、缺工作流、实际节点不支持的参数退出 4。不得隐式切换工作流族或截断输入。
2. Drive 只接受 gpu=l4 或 a100，匹配 Notebook 内置图。HTTP 的 auto 读取 /system_stats，L4 选 l4，A100 总显存 ≥70 GiB 选 a100。低于阈值的 A100、未知型号或设备选择有歧义时报 GPU_SELECTION_REQUIRED，允许用户显式配置合适的低配 Profile。阈值仅为调度策略。
3. 内置 submit 必须与 Profile 档位一致。自定义图仅能通过 HTTP 显式 submit，必须来自可信工作流目录，不得同名覆盖。每次扫描最新文件，正式提交绑定图摘要。名称碰撞、缺图、节点循环或绑定歧义在推理前失败。
4. 仅修改允许的直值字段。PROMPT、NEG、IMAGE_1 等标题按 [ARCHITECTURE.md](ARCHITECTURE.md) 解析。种子只写入参与加噪的 seed 或 noise_seed。Krea 风格按输入顺序追加 LoadImage 至 image2、image3。禁止把节点连接数组替换为字符串。工作流能力以实际图为准。
5. 预检与执行要使用同一份规范化计划逻辑。预检不锁资源，正式提交重新确认能力。发生模型、GPU 或素材变化时先让用户知晓再执行。首版无服务端预留或预检令牌。

## 5　JSON 线协议

对象字段均为必需，另行注明的除外。可空字段显式为 null。数组无成员时为 []。时间统一 RFC 3339 UTC。schema_version 固定为整数 1。成功有 data 和 warnings，无 error。失败有 error，无 data，warnings 可选。警告是稳定的大写字符串数组。message 可本地化，不据此分支。

```json
{"schema_version":1,"ok":true,"data":{"job_id":"61f5570f1ac24c37bcf18786f7030c84","request_id":"art-001","profile":"colab-l4","backend":"drive","workflow":"krea2_gen_l4","status":"STAGED","seed":0,"remote_id":null,"media_count":0,"next_action":"RUN_NOTEBOOK"},"warnings":[]}
```

```json
{"schema_version":1,"ok":false,"error":{"code":"SUBMISSION_UNKNOWN","message":"提交后连接中断，请核对原任务。","job_id":"61f5570f1ac24c37bcf18786f7030c84","retryable":false,"next_action":"RECONCILE"}}
```

| 对象 | 字段与类型 |
|---|---|
| Version | name 固定 starcomfyctl，version 为 SemVer 字符串，contract_version 为字符串 "1.0" |
| Profile | name 字符串，backend 为 drive 或 http，gpu 为 l4、a100 或 auto。profile list.items 使用该对象 |
| Check | name 字符串、ok 布尔值、code 字符串。doctor.checks 为 Check 数组 |
| Workflow | name、action、model、gpu 字符串，min_images、max_images 非负整数，supports_negative、supports_seed 布尔值。自定义图 action=submit，model=custom，gpu 可取 any |
| Plan | dry_run=true、profile、backend、workflow、image_count、seed、width、height、frames、fps。profile、backend、workflow 为字符串，image_count 为整数。seed 和媒体参数为数值或 null，不适用或动态尺寸用 null。禁止 job_id 或 remote_id |
| Job | job_id、request_id、profile、backend、workflow、status、next_action 为字符串，seed 为非负整数或 null，remote_id 为远端 prompt_id 字符串或 null，media_count 为非负整数。失败时可加 failure_code |
| Artifact | path 为已验证的绝对路径，bytes 为正整数，sha256 为 64 位小写十六进制，reused 为布尔值。fetch.artifacts 至少一项 |
| Error | code、message、next_action 字符串，retryable 布尔值，job_id 有本地任务时为该编号，否则 null。可选 details 仅含脱敏信息 |

## 6　任务、状态和退出码

### 6.1　请求去重

以本机同一个数据库中的 request_id 为唯一键。首次提交前验证语法、输入和静态配置。对已存在的编号先做意图比较，再决定是否需要任何远端探测。意图含目标环境标识、规范化动作与模型或显式工作流、提示词原文、有序素材内容摘要、负向值及显式种子或 AUTO。排除展示参数、请求编号和预检标志。-1 与省略等价。相同文件内容换路径可复用。

- 首次请求在本地事务冻结实际种子、图摘要和计划。使用唯一约束和条件更新取得一次提交权。网络请求在事务外执行。
- 同 ID 同意图返回原 Job 与 REQUEST_REUSED 警告，退出 0，即使原状态是 FAILED 或 UNKNOWN 也只报告快照。不得再 POST、发布、重复上传或重抽种子。同 ID 不同意图返回 REQUEST_CONFLICT，退出 8，保留原记录。
- 若 POST /prompt 后断开、响应无法判读或缺少有效 prompt_id，标记 UNKNOWN。若崩溃留下 SUBMITTING，恢复时先核对原后端，不能自动抢占重发。原生接口无法保证分布式严格一次。不同本地数据库间也不提供去重。
- 恢复、同一请求的重复调用、等待及下载均不创建新创作意图。历史查询不依赖原输入文件仍然存在。查询身份以 job_id 为准，绝不把 client_id 或 prompt_id 当成本地编号。

**黑盒测试与 Go 实现对齐。** 首次并发写入时应等待同一请求的建档事务提交。已存在的 PREPARED 或 SUBMITTING 记录可直接返回，但必须有稳定的 job_id 和种子。对于已有 UNKNOWN 任务，查询或同 ID 重复调用返回原状态，不允许以“重试”为由再次发送 POST。

### 6.2　状态和下一步

| Job.status | Job.next_action | 判定与行为 |
|---|---|---|
| PREPARED / SUBMITTING | CHECK_STATUS | 已在本地登记或提交中，无权推断远端已接单 |
| STAGED | RUN_NOTEBOOK | Drive 本机写入完成。空输出目录仍为 STAGED |
| ACCEPTED / PENDING / RUNNING | CHECK_STATUS | 已收到 prompt_id、队列等待、队列运行。允许直接跳过中间状态 |
| COMPLETED | FETCH 或 INSPECT_OUTPUT | HTTP 历史明确成功。有正式媒体时 FETCH，无媒体时 INSPECT_OUTPUT 并警告 NO_OUTPUT |
| AVAILABLE | FETCH | Drive 有至少一个可读的稳定媒体。允许后续追加文件 |
| FAILED | INSPECT_FAILURE | 后端明确失败，禁止自动重做 |
| UNKNOWN | RECONCILE | 缺确认或状态证据，后续取得明确证据可恢复 |

status 与 jobs show 成功读取任何状态均退出 0。status 遇只读网络失败退出 5，保留之前有效状态。HTTP 先查 history，再核对 queue，缺失后短暂退避再查历史，仍缺失才转 UNKNOWN。终态不得因历史过期倒退成排队状态。

wait 默认在 STAGED 立即返回 0 和 RUN_NOTEBOOK。Drive 显式 --wait-for-output 才等待可用文件。对 COMPLETED 或 AVAILABLE 返回 0，即使有 NO_OUTPUT 警告也停止等待。FAILED 返回 7，UNKNOWN 返回 8，截止时间到返回 6。Ctrl+C 仅停止本地观察，正常处理到信号时返回 130。禁止连带中断远端任务。

fetch 仅对已有正式媒体的 COMPLETED 或 AVAILABLE 成功。输出默认在 outputs 配置根下以 job_id 建子目录。--output 是工作区相对或绝对目录，必须位于允许的输出根内。对 HTTP 仅取 output，过滤临时预览。流式写入同目录临时文件，校验后原子发布。重复 fetch 验证原有内容，相同则 reused=true，不同则拒绝覆盖。失败时保留已完成文件，再次执行只补缺失项。Drive 取回当前集合，不宣称全部同步完毕。

### 6.3　失败分类

| 退出码 | error.code | error.next_action | retryable |
|---:|---|---|---|
| 0 | 成功，无 error | 按 data 解释 | 不适用 |
| 1 | INTERNAL_ERROR | INSPECT_FAILURE | false |
| 2 | INVALID_ARGUMENT、INVALID_IMAGE、PATH_DENIED | FIX_INPUT | false |
| 3 | CONFIG_INVALID、PROFILE_NOT_FOUND、AUTH_REQUIRED、TARGET_CHANGED | CHECK_CONFIG | false |
| 4 | WORKFLOW_INVALID、MODEL_MISSING、GPU_SELECTION_REQUIRED、UNSUPPORTED_CAPABILITY | CHECK_WORKFLOW | false |
| 5 | BACKEND_UNAVAILABLE、READ_FAILED | CHECK_CONNECTION | 仅可安全重试的只读查询为 true |
| 6 | WAIT_TIMEOUT、NOT_READY | CHECK_STATUS | true |
| 6 | NO_OUTPUT | INSPECT_OUTPUT | false |
| 7 | SUBMISSION_REJECTED、EXECUTION_FAILED | INSPECT_FAILURE | false |
| 8 | SUBMISSION_UNKNOWN、REQUEST_CONFLICT、JOB_UNKNOWN | RECONCILE | false |
| 9 | JOB_NOT_FOUND、STORE_ERROR、OUTPUT_CONFLICT、INTEGRITY_ERROR | CHECK_STORAGE | false |
| 130 | INTERRUPTED | CHECK_STATUS | false |

错误优先级为语法、配置、输入与能力、提交结果、存储。若已发出远端提交且不能确认结果，优先返回 8，不能把它降为可重试网络失败。fetch 对未完成任务返回 NOT_READY，明确失败返回 EXECUTION_FAILED，UNKNOWN 返回 JOB_UNKNOWN。retryable 只允许重试同一安全观察或取回动作，禁止将其解释成新建任务许可。

## 7　后端一致性与安全

- Drive 按请求协议写 inbox/<job_id>/input.png、input2.png、input3.png，按实际数量裁剪。处理 EXIF 后转 RGB PNG。最后原子发布 request.json。字段为 image_count、workflow、prompt、negative、seed。不得触碰 Notebook 的执行按钮。output/<job_id>/ 只接受通过大小稳定及媒体校验的文件。
- HTTP 只读 /system_stats、/object_info、/history/{prompt_id}、/queue 及 /view。仅正式提交可 POST /upload/image 和 /prompt。禁用 POST 透明重试。完整图用 prompt 字段，独立 UUID 用 client_id，返回 prompt_id 映射到 remote_id。记录本地提交权后才允许上传。
- 所有输入、输出与工作流都验证真实父目录、软链接、Windows 联接、UNC 与盘符边界。远端文件名不得决定本地路径。拒绝跨根写入。不要在 stdout、stderr、SQLite 或诊断中记录访问令牌、原图、完整提示词和整份远端响应。Drive 请求本身含创作内容，应按私有数据保护。

## 8　开发门槛与变更管理

先写契约测试，再实现 Cobra 命令和 Go Core。按 version → profile → workflow → dry-run → SQLite → HTTP → Drive → Skill 顺序交付。每个 PR 说明影响的命令、最小响应、错误码、兼容性与测试证据。禁止在验收失败时仅放宽断言。

1. 首道门槛运行 python contract_test.py --binary <可执行文件绝对路径>。使用 Python 3.11+ 标准库，仅测试工具需要 Python。测试在临时目录内创建隔离配置，HTTP 请求只指向模拟回环服务。仅对可信构建运行。退出 0 才算通过。
2. Go 单元测试覆盖全部图及节点映射、非法文件、重复参数、中文路径、错误码和序列化。并发测试以相同 request_id 同时启动多个进程，断言最多一次远端提交。
3. 集成测试增加模拟上传、断线、损坏响应、登录 HTML、历史与队列竞态、部分下载、符号链接逃逸、数据库锁、进程重启和目标变更。检查无敏感信息出现在错误或日志。
4. 实机验收覆盖 Windows 无本机 Python 的 CLI、Colab 人工任务、独立 GPU 单图与视频、Agent 跨会话恢复。记录设备、服务版本、命令、预期、实际与脱敏日志。模拟通过不代表真实推理通过。
5. 同一主版本只允许兼容性扩展。新增可选字段可用次版本。删除、重命名、类型改变、改变默认副作用或退出码需新主版本和迁移表。新增机器分支枚举需评估旧 Agent 的停止策略，旧客户端遇未知状态必须停止写操作并保留任务号。每次同步更新 SKILL.md、契约和测试。

### 本地和 CI 运行示例

在项目根目录运行以下命令。Windows 示例使用独立的临时配置，不需要连接真实 GPU。依赖测试环境有 Python 3.11 或更新版本，正式 CLI 用户不需要 Python。

```powershell
go test ./...
go build -o ./starcomfyctl.exe ./cmd/starcomfyctl
python ./tests/contract_test.py --binary ./starcomfyctl.exe
```

脚本覆盖受控的 CLI 成功与失败路径，使用临时目录和回环模拟服务，不替代完整 ComfyUI 节点验证。开发者需要用真实版本的 /object_info 补充集成测试。任何测试失败均需保留退出码和脱敏证据，不得将未实现命令标为已通过。

SKILL.md 是项目级调用说明，预编译二进制通过 GitHub Releases 发布。
