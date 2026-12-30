# 工作流与模型依赖索引

以下索引从 随包 API 图和 models.json 自动提取。编号用于排查具体快照，不应作为所有工作流的固定节点 ID。Krea 风格图的第二、第三张图由运行时追加。

| 预设 | 输入图 | 正向节点 | 种子节点 | 依赖编号 |
|---|---:|---|---|---|
| [flux_gen_a100](../workflows/flux_gen_a100.json) | 0 | 3 | 7 | 14, 19, 1 |
| [flux_gen_l4](../workflows/flux_gen_l4.json) | 0 | 3 | 7 | 16, 19, 2 |
| [krea2_gen_a100](../workflows/krea2_gen_a100.json) | 0 | 5 | 7 | 3, 15, 20 |
| [krea2_gen_l4](../workflows/krea2_gen_l4.json) | 0 | 5 | 7 | 4, 15, 20 |
| [krea2_style_a100](../workflows/krea2_style_a100.json) | 1–3 | 8 | 12 | 3, 15, 20, 13 |
| [krea2_style_l4](../workflows/krea2_style_l4.json) | 1–3 | 8 | 12 | 4, 15, 20, 13 |
| [qwen_edit_a100](../workflows/qwen_edit_a100.json) | 1 | 5 | 12 | 17, 20, 5 |
| [qwen_edit_l4](../workflows/qwen_edit_l4.json) | 1 | 5 | 13 | 17, 20, 6, 12 |
| [wan22_i2v_a100](../workflows/wan22_i2v_a100.json) | 1 | 4 | 9 | 18, 22, 7, 8 |
| [wan22_i2v_l4](../workflows/wan22_i2v_l4.json) | 1 | 4 | 9 | 18, 21, 11 |
| [wan22_t2v_a100](../workflows/wan22_t2v_a100.json) | 0 | 3 | 8 | 18, 22, 9, 10 |
| [wan22_t2v_l4](../workflows/wan22_t2v_l4.json) | 0 | 3 | 8 | 18, 21, 11 |

## 权重路径

按所选行的编号下载依赖。同一路径只需保存一次。下载链接来自随包清单，可能随上游部署边界。请先确认仓库权限、文件版本及许可。

| 编号 | 模型分类与文件 | 来源 |
|---:|---|---|
| 1 | `diffusion_models/flux3-image-klein-base-bf16.safetensors` | [来源1](https://huggingface.co/black-forest-labs/flux-3-image-klein-comfy/resolve/main/diffusion_models/flux3-image-klein-base-bf16.safetensors) |
| 2 | `diffusion_models/flux3-image-klein-int8-convrot.safetensors` | [来源1](https://huggingface.co/black-forest-labs/flux-3-image-klein-comfy/resolve/main/diffusion_models/flux3-image-klein-int8-convrot.safetensors) |
| 3 | `diffusion_models/krea2_turbo_bf16.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Krea-2/resolve/main/diffusion_models/krea2_turbo_bf16.safetensors) |
| 4 | `diffusion_models/krea2_turbo_fp8_scaled.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Krea-2/resolve/main/diffusion_models/krea2_turbo_fp8_scaled.safetensors) |
| 5 | `diffusion_models/qwen_image_edit_2511_bf16.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Qwen-Image-Edit_ComfyUI/resolve/main/split_files/diffusion_models/qwen_image_edit_2511_bf16.safetensors) |
| 6 | `diffusion_models/qwen_image_edit_2511_fp8mixed.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Qwen-Image-Edit_ComfyUI/resolve/main/split_files/diffusion_models/qwen_image_edit_2511_fp8mixed.safetensors) |
| 7 | `diffusion_models/wan2.2_i2v_high_noise_14B_fp16.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/diffusion_models/wan2.2_i2v_high_noise_14B_fp16.safetensors) |
| 8 | `diffusion_models/wan2.2_i2v_low_noise_14B_fp8_scaled.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/diffusion_models/wan2.2_i2v_low_noise_14B_fp8_scaled.safetensors) |
| 9 | `diffusion_models/wan2.2_t2v_high_noise_14B_fp16.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/diffusion_models/wan2.2_t2v_high_noise_14B_fp16.safetensors) |
| 10 | `diffusion_models/wan2.2_t2v_low_noise_14B_fp8_scaled.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/diffusion_models/wan2.2_t2v_low_noise_14B_fp8_scaled.safetensors) |
| 11 | `diffusion_models/wan2.2_ti2v_5B_fp16.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/diffusion_models/wan2.2_ti2v_5B_fp16.safetensors) |
| 12 | `loras/Qwen-Image-Edit-2511-Lightning-4steps-V1.0-bf16.safetensors` | [来源1](https://huggingface.co/lightx2v/Qwen-Image-Edit-2511-Lightning/resolve/main/Qwen-Image-Edit-2511-Lightning-4steps-V1.0-bf16.safetensors) |
| 13 | `loras/krea2_style_reference.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Krea-2/resolve/main/loras/krea2_style_reference.safetensors) |
| 14 | `text_encoders/qwen3vl_4b_bf16.safetensors` | [来源1](https://huggingface.co/black-forest-labs/flux-3-image-klein-comfy/resolve/main/text_encoders/qwen3vl_4b_bf16.safetensors) |
| 15 | `text_encoders/qwen3vl_4b_fp8_scaled.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Krea-2/resolve/main/text_encoders/qwen3vl_4b_fp8_scaled.safetensors) |
| 16 | `text_encoders/qwen3vl_4b_int8_convrot.safetensors` | [来源1](https://huggingface.co/black-forest-labs/flux-3-image-klein-comfy/resolve/main/text_encoders/qwen3vl_4b_int8_convrot.safetensors) |
| 17 | `text_encoders/qwen_2.5_vl_7b_fp8_scaled.safetensors` | [来源1](https://huggingface.co/Comfy-Org/HunyuanVideo_1.5_repackaged/resolve/main/split_files/text_encoders/qwen_2.5_vl_7b_fp8_scaled.safetensors) |
| 18 | `text_encoders/umt5_xxl_fp8_e4m3fn_scaled.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.1_ComfyUI_repackaged/resolve/main/split_files/text_encoders/umt5_xxl_fp8_e4m3fn_scaled.safetensors) |
| 19 | `vae/flux2-vae.safetensors` | [来源1](https://huggingface.co/black-forest-labs/flux-3-image-klein-comfy/resolve/main/vae/flux2-vae.safetensors) |
| 20 | `vae/qwen_image_vae.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Krea-2/resolve/main/vae/qwen_image_vae.safetensors) · [来源2](https://huggingface.co/Comfy-Org/Qwen-Image_ComfyUI/resolve/main/split_files/vae/qwen_image_vae.safetensors) |
| 21 | `vae/wan2.2_vae.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/vae/wan2.2_vae.safetensors) |
| 22 | `vae/wan_2.1_vae.safetensors` | [来源1](https://huggingface.co/Comfy-Org/Wan_2.2_ComfyUI_Repackaged/resolve/main/split_files/vae/wan_2.1_vae.safetensors) |
