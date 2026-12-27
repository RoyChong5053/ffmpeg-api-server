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
| LOQ | CachyOS, Ryzen 7 7435HS 16T + RTX 4060 | `~/LLM/ffmpeg-api-server.sh` | `ffmpeg` / 11450 | worker 内 min(nproc,8)，无 nice（主力节点） | FF-LOQ (id=100, weight 10) | ✅ 已部署 |
| m64 | Ubuntu, Core2 Duo 2T（one-api 控制面） | 同上（generic） | `ffmpeg` / 11450 | `FFMPEG_WORKER_NICE=10` + `THREADS=2` | FF-M64 (id=101, weight 1, base_url 127.0.0.1) | ✅ 已部署 |
| d3180 | Kali, Celeron N3060 2T | 同上（generic） | `ffmpeg` / 11450 | `NICE=10` + `THREADS=2` | FF-D3180 (id=102, weight 2, 192.168.100.38) | ✅ 已部署 |
| gt20 | Termux aarch64 8T | 同上（generic） | `ffmpeg` / 11450 | 默认 min(nproc,8) | FF-GT20 (id=103, weight 5, 192.168.100.242) | ✅ 已部署 |
| lgv35 | Termux aarch64 6T | 同上（generic） | `ffmpeg` / 11450 | 默认；**SELinux: 新文件 `chcon --reference` 现有文件** | FF-LGV35 (id=104, weight 4, 192.168.100.252) | ✅ 已部署 |
| mate10 | Termux aarch64 2T | 同上（generic） | `ffmpeg` / 11450 | 默认 | FF-MATE10 (id=105, weight 2, 192.168.100.22) | ✅ 已部署 |
| Instabox VPS | Debian 13, 4C/8G x86（租） | VPS 上 `~/LLM/ffmpeg-api-server.sh`（systemd 系统服务） | **无 modeldeck**：m64 ssh -L 隧道 11451→VPS:11450，渠道直连 worker | THREADS=4 + nice 10 | FF-Instabox (id=106, weight 8) | ✅ 已部署（详见 instabox-vps-skill.md） |

全部设备 worker 均报告 host=FF-<DEV>（`FFMPEG_WORKER_NAME` entry env；Termux 主机名全是 localhost）。
真实照片 E2E（2026-12-28）：12 次 webp 请求 6 节点全命中，输出与本地手动 ffmpeg 转档一致。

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

## Hub WebUI（M3，部署在 m64）

批量图片压缩编排层：扫描（本地目录/WebDAV）→ 勾选 → 预设 → 经 one-api `/v1/ffmpeg` 派发到舰队 →
写回镜像路径 → post-action → 统计。设计详见 plan.md §10。

- 部署：m64 `~/LLM/ffmpeg-hub.sh`（构建-if-stale，`CGO_ENABLED=0`），数据目录
  `~/.local/state/ffmpeg-hub/`（settings.json 0600 存 token + jobs.json 续跑）。
- 访问：LOQ 浏览器 `http://192.168.10.2:8300`；首启日志打印 auth token（也存 settings.json）。
- 设置 UI 里填 one-api 地址与用户 token（E2E token models 限定 ffmpeg-* 即可）；
  WebDAV（192.168.100.20:11437）当前离线，恢复后可在设置里配 + 测试连通。
- 启动/重启：`pkill -f ffmpeg-hub && nohup ~/LLM/ffmpeg-hub.sh >> ~/.local/state/ffmpeg-hub/hub.log 2>&1 &`
  （先 `mkdir -p` 数据目录；将来 service 化）。

## 能力标签与 models 字段

worker 启动时检测编码器，只广播会做的：`ffmpeg`（万能）、`ffmpeg-webp`、`ffmpeg-avif`（需 libaom-av1）、`ffmpeg-jpg`、`ffmpeg-png`。
渠道 `models` 字段只写该设备真实具备的标签 → one-api abilities 路由保证任务只派给会做的机器。
termux 手机若缺 libaom-av1 就只有 webp/jpg/png。

## 部署踩坑记录（2026-12-28 舰队部署实测）

1. **Termux 二进制必须是 bionic PIE**：从 x86_64 Linux 交叉编译（`GOOS=linux GOARCH=arm64`，
   静态或 `-buildmode=pie`+glibc interpreter）的二进制在 Android 上报
   `unexpected e_type: 2` 或直接找不到 `/lib/ld-linux-aarch64.so.1`。
   正确做法：在有 Termux go 的设备（gt20）上原生构建，scp 二进制到其他 Termux 设备；
   或在设备本机构建（lgv35/mate10 无 go）。替换后 `chcon --reference=旧文件 新文件`（SELinux）。
2. **entries.yaml 追加前先确认文件以换行结尾**：gt20 的文件尾无换行，`cat >>` 把新 entry
   拼到上一个 entry 的 tag 行里，YAML 直接解析失败。稳妥流程：`cp` 备份 → `echo "" >>` →
   `cat fragment >>` → `./deck validate -config ...` 通过后再重启/reload。
3. **热加载**：`POST /api/config/reload`（Bearer DECK_TOKEN）改 entries 后零停机生效；
   但 modeldeck 二进制更新（如 /v1/ffmpeg 白名单）必须重启进程。
   m64/d3180: `systemctl --user restart modeldeck`；Termux: `./start-termux.sh stop && BG=1 ./start-termux.sh`。
4. **重启 deck 会杀掉在跑的子 worker**（ttl 保温的也会）；无状态设计下下次请求自动重拉，可接受。
5. **one-api 渠道 base_url**：m64 上的渠道用 `http://127.0.0.1:12688`（one-api 同机）；
   其他设备用 LAN IP（192.168.100.x）。m64 双网卡（10.2 有线 / 100.78 Wi-Fi），到 100.x 全可达。
6. **webp 对已压缩源无增益属正常**：1080p mjpeg 照片（342KB）→ webp q80 ≈ 366KB（107%）；
   avif crf30 → 238KB（-30%）。验收看 avif/大源图，别用 webp 判断 worker 是否正常。
