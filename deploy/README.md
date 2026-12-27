# 多设备部署

本目录保存各设备实际使用的 `ffmpeg-api-server.sh` 启动脚本与 modeldeck entry 片段，
以及 one-api 渠道模板。**不包含任何 token**；渠道 key 必须在 one-api 管理界面/API 单独填入。

## 运行模式（与 kokoro-tts / audio8-asr 一致）

```
one-api (m64:3000) ──HTTP──> 各设备 modeldeck (:12688, Bearer DECK_TOKEN)
                                  │ ByModel(能力标签) 找 entry
                                  ▼ 按需拉起 ~/LLM/ffmpeg-api-server.sh (ttl 180s 保温)
                              ffmpeg worker (127.0.0.1:11450, 无状态)
```

- 请求/响应 body 原样透传（base64 图片）；one-api 只看 `model` 字段做路由。
- 渠道必须 `local_model: true`（免 relay 超时上限）+ `supported_endpoints: ["ffmpeg"]`。
- worker 只绑 127.0.0.1，对外只暴露 modeldeck；远端设备（vastai/vps）走 tailscale。

## 设备一览

| 设备 | 系统/硬件 | 启动脚本 | entry/端口 | 线程/调优 | one-api 渠道 | 状态 |
|---|---|---|---|---|---|---|
| LOQ | CachyOS, Ryzen 7 7435HS 16T + RTX 4060 | `~/LLM/ffmpeg-api-server.sh` | `ffmpeg` / 11450 | worker 内 min(nproc,8)，无 nice（主力节点） | FF-LOQ (weight 10) | ✅ M1 已验证 |
| m64 | Ubuntu, Core2 Duo 2T（one-api 控制面） | 待部署 | `ffmpeg` / 11450 | `nice -n 10` + `FFMPEG_WORKER_THREADS=2` | FF-M64 (weight 1, priority 最低) | M2 |
| d3180 | Kali, Celeron N3060 2T | 待部署 | `ffmpeg` / 11450 | `nice 10` + threads 2（照 kokoro 经验） | FF-D3180 | M5 |
| gt20 | Termux aarch64 8T | 待部署 | `ffmpeg` / 11450 | threads 按 nproc | FF-GT20 | M5 |
| lgv35 | Termux aarch64 8T | 待部署 | `ffmpeg` / 11450 | **SELinux: 拷贝后 `chcon --reference` 现有文件** | FF-LGV35 | M5 |
| mate10 | Termux aarch64 4T | 待部署 | `ffmpeg` / 11450 | cpuset 锁 4 核 | FF-MATE10 | M5 |
| vastai/vps | 租卡实例 | install 模板 | tailscale 暴露 | CPU 预算 50% + nice 10 | 临时渠道 | M5+ |

Termux 项目路径惯例：`/data/data/com.termux/files/home/app/ffmpeg-api-server`。
modeldeck 脚本目录：`~/LLM/`（Termux 上是 `$PREFIX/../../home/.../LLM` 即 `~/LLM`）。

## 单设备部署步骤（以 LOQ 为例，M1 已执行）

1. 克隆本仓库到设备 `~/app/ffmpeg-api-server`（Termux 用对应 home 路径）。
2. 确认 `ffmpeg` 在 PATH 且有需要的编码器：`ffmpeg -hide_banner -encoders | grep -E "libwebp|libaom|mjpeg|png"`。
3. 拷贝 `deploy/devices/<dev>/ffmpeg-api-server.sh` → `~/LLM/ffmpeg-api-server.sh`，`chmod +x`。
4. `~/.config/modeldeck/entries.yaml` 先备份 `.bak-YYYYMMDD`，再追加 `deploy/devices/<dev>/modeldeck-entry.yaml` 里的 entry（注意缩进 4 空格对齐现有 entries）。
5. modeldeck 需含 `/v1/ffmpeg` 白名单（proxy.go commit 07762e9 起）：重建 `./update_build.sh` 后重启服务（LOQ: `systemctl --user restart modeldeck`；m64 旧版无 reload API，同样重启）。
6. 验证：`curl -H "Authorization: Bearer $DECK_TOKEN" http://127.0.0.1:12688/v1/models` 应列出 ffmpeg 系列；再发一个 `op:"probe"` 请求。
7. one-api 建渠道：照 `deploy/one-api/ffmpeg-channel.template.json`，base_url 填该设备 LAN/tailscale 地址 + `:12688`，models 只填该设备实际会的能力标签，key 填该设备 DECK_TOKEN。
8. E2E：`ONEAPI_BASE=... ONEAPI_TOKEN=sk-... python3 scripts/e2e_test.py --model ffmpeg-webp`，响应 `host` 字段应为目标设备名。

## 能力标签与 models 字段

worker 启动时检测编码器，只广播会做的：`ffmpeg`（万能）、`ffmpeg-webp`、`ffmpeg-avif`（需 libaom-av1）、`ffmpeg-jpg`、`ffmpeg-png`。
渠道 `models` 字段只写该设备真实具备的标签 → one-api abilities 路由保证任务只派给会做的机器。
termux 手机若缺 libaom-av1 就只有 webp/jpg/png。
