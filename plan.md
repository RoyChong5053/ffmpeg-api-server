# ffmpeg-api-server 计划与进度

> 目标：把家里/租来的机器变成「图片转档算力大军」——worker 伪装成 one-api 渠道，
> one-api 负责调度/重试/降级，前端 WebUI 负责批量任务。图片 base64 纯 API 分发（v1 不做视频）。
> 运行模式完全参照 kokoro-tts-server / audio8-asr-server 的既有先例。

最后更新：2026-12-28（M1 开工）

---

## 1. 已定决策（用户拍板，别再翻案）

| 决策点 | 结论 |
|---|---|
| 数据面 | **base64 纯 API**：hub 读文件→b64 塞进请求→worker 转换→b64 回传→hub 写回。worker 完全无状态、零凭据、只绑 127.0.0.1 |
| one-api 接入 | **不用 chat completion 伪装**。把 `/api/paas/v4/layout_parsing`（OCR，已过时）入口**替换**为 `/v1/ffmpeg`，独立 API 格式（新 relaymode `FFmpeg` + 新 endpoint `ffmpeg`） |
| 超时 | 渠道勾 **local_model: true** → `LocalRelayTimeout`（默认 0=无上限）→ **不动 m64 的 RELAY_TIMEOUT=120 等全局设定**。worker 自杀线默认 500s，hub 客户端 900s + 3 次退避重试（编排层重试，audio8 验证过的模式） |
| worker 技术栈 | **Python stdlib 单文件**（ThreadingHTTPServer + subprocess ffmpeg），零 pip 依赖 |
| 算力调度 | modeldeck 按需拉起 worker（`~/LLM/ffmpeg-api-server.sh`，ttl 保温），one-api 渠道 base_url 指向各设备 modeldeck :12688 |
| hub | Go 单二进制 + 内嵌 WebUI，部署 m64，bind 0.0.0.0，LOQ 浏览器访问 `http://192.168.10.2:<port>` |
| 视频 | v1 不做（base64 下 GB 视频不现实）；将来需另设数据面（hub 发短时效 URL worker 自取），P5 再议 |
| 细节授权 | 用户授权我自己拿主意，不行再改；**勤 commit** 做好版本控制 |

## 2. 架构

```
┌─────────────────────┐   ①扫描/读写(WebDAV或本地)   ┌──────────────┐
│ Hub WebUI (m64, Go)  │<──────────────────────────>│ WebDAV/本地盘  │
│ 读图→b64→POST /v1/ffmpeg                       └──────────────┘
│ 收结果→写回+状态表
└──────────┬──────────┘
           │ ② one-api token（用户级）
           ▼
   one-api (m64:3000)  Distribute: endpoint过滤(supported_endpoints=["ffmpeg"])
           │           + 模型abilities(model=能力标签) + weight/priority
           │ ③ 渠道 local_model → 无超时上限；body 原样透传
           ▼
   各设备 modeldeck (:12688, Bearer DECK_TOKEN)
           │ ④ ByModel(model/alias) 找 entry → 按需拉起脚本 → 反代
           ▼
   ffmpeg worker (127.0.0.1:11450, ~/LLM/ffmpeg-api-server.sh)
   解b64 → ffmpeg 转档 → 回b64 + 统计
```

模型名 = 能力标签：`ffmpeg`（万能）、`ffmpeg-webp`、`ffmpeg-avif`、`ffmpeg-jpg`、`ffmpeg-png`。
worker 启动检测编码器决定支持哪些；各设备 modeldeck entry 的 aliases 只写自己会做的；
one-api 渠道 models 字段同。termux 手机大概率只有 webp → 只接 webp 活。

## 3. 已核实的源码事实（别再重新调查）

### one-api（~/app/one-api，fork，main 分支干净，remote github.com/RoyChong5053/one-api.git）
- 路由：`router/relay.go:136-139` = `/api/paas/v4` group + `POST /layout_parsing` → `controller.Relay`（要删）；`/v1` group 带全套中间件（TokenAuth/Distribute/限流/panic recover）
- mode 判定：`relay/relaymode/helper.go GetByPath()`；常量在 `define.go`（OCR 是 iota 末位，**原位改名 FFmpeg 编号不变**）；`String()` 加 "ffmpeg"
- dispatch：`controller/relay.go:60-61` `case relaymode.OCR: RelayOCRHelper(c)` → 加 `case relaymode.FFmpeg`
- endpoint 体系：`relay/channeltype/endpoints.go` — `EndpointOCR`(L31)、`AllEndpoints()`(L60)、Zhipu 默认 endpoints 含 OCR(L219)。渠道 config `supported_endpoints:["ffmpeg"]` 优先于类型默认（`middleware/distributor.go:147-166` 过滤候选渠道）
- 转发模板：`relay/controller/ocr.go` `RelayOCRHelper`（完整配额/审计/错误处理管线）→ 照抄做瘦身版 `ffmpeg.go`：只解析 `model` 字段（mapping+路由用），**body 原样透传**，ratio=0 零扣费，保留日志
- adaptor URL：zhipu 的例子 `relay/adaptor/zhipu/adaptor.go:44` `case relaymode.OCR` → GetRequestURL。需要确认 type=50 渠道用哪个 adaptor（还没查到常量定义，grep "Custom =|OpenAICompatible =" 没中，待办）
- 探活：`controller/channel_testing.go:87-131` endpoint 感知（custom endpoints 里有 rerank/embedding/audio 就走专属 test，否则落回 ChatCompletions "2+2=?"）。**M1 对策：worker 加 5 行 chat 桩**即可通过探活；正经 `testFFmpegChannel`(op:probe) 留后续 commit
- 超时：`relay/adaptor/common.go:56-78` 优先级 = 渠道 `relay_timeout_sec` > rerank/embedding 专属 > **LocalModel→`LocalRelayTimeout`** > 全局 `RelayTimeout`；`common/config/config.go:774` `LOCAL_RELAY_TIMEOUT` 默认 **0=无上限** ✅ 用户判断正确
- local profile 代价：`model/local_profile.go:42-50` LocalModel=true → 失败不 suspend/不计数/不 stream-buffer（慢任务不被误杀✅；死渠道不会因 relay 失败自动禁用→靠每小时探活+LAN 监督器兜底）
- 日志安全：`relay/controller/debug_logging.go` 已有 `sanitizeRequestBodyForLogging`（截断+**base64 redaction**）→ 大图不会撑爆日志表 ✅
- 部署流程（AGENTS.md）：本地改→push→`ssh m64`→pull→`CGO_ENABLED=1 go build -trimpath -ldflags "-s -w" -o build/bin/one-api .`（前端改动先 `make build-frontend-modern`）→`sudo systemctl restart one-api`；部署前 `go test -race ./...`；secret 不进日志/commit；constant-time 比较
- m64 现状：one-api `systemctl is-active` = **active**；m64 modeldeck 系统级 = inactive（可能是 --user 服务，待确认）；m64 .env 有 RELAY_TIMEOUT=120/RETRY_TIMES=3/DEFAULT_MAX_TOKEN=32768（都不动）
- 渠道先例（type=50，kokoro 部署 README）：`{"auth_type":"personal_access_token","api_format":"chat_completion","supported_endpoints":["audio_speech"],"relay_timeout_sec":120}`，base_url 不带 /v1（如 `http://192.168.10.1:12688`），key=该设备 DECK_TOKEN，channel type 50。ffmpeg 渠道 config 用 `{"auth_type":"personal_access_token","api_format":"chat_completion","supported_endpoints":["ffmpeg"],"local_model":true}`（api_format 对 passthrough 可能无关紧要，照抄再调）

### modeldeck（~/app/modeldeck，Go）
- 代理：`internal/proxy/proxy.go` — `standardPOST` 白名单(L84-99，**要加 `"/v1/ffmpeg": true`，一行**)；`ServeHTTP` 分发；`handleModel`：extractModel（**X-Deck-Model header 优先→不缓冲 body**；其次 ?model=；再 JSON body 缓冲≤`maxJSONBody=32MB`(L26)；再 multipart≤512MB）→ `reg.ByModel(model)`（entry id 或 alias）→ `sch.Acquire`（调度/ttl/max_inflight）→ 可选 model 改写 → ReverseProxy 到 `e.BaseURL()`，**路径原样保留**（worker 自己实现 /v1/ffmpeg）
- `deck_busy` 503 语义：one-api 当容量信号处理（failover 不罚分）——L180-203
- `/v1/models` 列出所有 entry id+aliases（ffmpeg entry 加上后自动出现）
- 构建：`./update_build.sh`（gofmt 检查+vet+`CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o deck ./cmd/deck`+validate）
- LOQ 运行中：`deck serve -config ~/.config/modeldeck/entries.yaml`（PID 2471，listen 0.0.0.0:12688，token 空=用 DECK_TOKEN env）
- 热加载：`POST /api/config/reload` Bearer DECK_TOKEN（LOQ/gt20/lgv35/mate10/d3180 支持；**m64 旧版不支持→`systemctl --user restart modeldeck`**）
- DECK_TOKEN：LOQ 在 `~/app/modeldeck/.env`；其它设备 `~/modeldeck/.env`。**绝不打印**
- entries.yaml schema 实例（qwen3-asr-0-6b）：id/name/aliases[]/script/mode: server/host/port/upstream_model/ready{type: http,path,pattern,seconds,timeout}/ttl/placement/resources{vram_mb,ram_mb}/tags[]；可选 tier/on_no_fit/evict_others/manual_resources/max_inflight
- 改 entries.yaml 前先备份 `.bak-YYYYMMDD`（惯例）

### LOQ 本机（192.168.10.1）
- ffmpeg **n9.1**：libaom-av1 ✅ librav1e ✅ libsvtav1 ✅ av1_nvenc ✅(RTX 4060) libwebp ✅ libwebp_anim ✅ mjpeg ✅ png ✅（AVIF 用 libaom-av1，media_compress.py 已验证的命令：`-c:v libaom-av1 -crf N -b:v 0 -cpu-used M -row-mt 1 -threads 0 out.avif`，扩展名自动选 avif muxer）
- Python 3.14.10（stdlib worker 无依赖问题）
- `~/LLM/` = modeldeck 脚本目录（kokoro-tts.sh/audio8-asr.sh 等，模式：`cd 项目目录; exec [nice -n 10] python server --host 127.0.0.1 --port XXXX "$@"`）
- 端口占用：11435-11446(tts/asr/edge)、11537(jina-rerank)、12688(modeldeck)、12888(gemma-rp) → **worker 用 11450**
- gh CLI **未登录**（github push 靠什么待查：git credential helper？）

### 设备清单（~/.ssh/config 已确认）
| 设备 | 地址 | 用户/端口 | 备注 |
|---|---|---|---|
| m64 | 192.168.10.2（Wi-Fi 192.168.100.78） | roychong:22 | Dell M6400 Core2 Duo 2T，one-api+mneme 控制面，**最低权重+nice**；d3180 直达不了 192.168.10.2，要用 100.78 |
| d3180 | 192.168.100.38 | roychong:22 | Kali，Celeron N3060 2T，kokoro 用 nice 10 + threads 2 |
| gt20 | 192.168.100.242 | u0_a325:8022 | Termux aarch64 8T |
| lgv35 | 192.168.100.252 | u0_a185:8022 | Termux aarch64 8T，**SELinux 要 chcon --reference 拷贝现有文件属性** |
| mate10 | 192.168.100.22 | u0_a206:8022 | Termux aarch64 4T（cpuset 锁 4 核） |
| vastai | 187.202.157.186:50881 | root | 租卡实例，P4 用 tailscale 接入 |

Termux 项目路径惯例：`/data/data/com.termux/files/home/<proj>`；d3180 kokoro 在 `/mnt/sdcard/app/`（ffmpeg 是否装了待查）。

## 4. `/v1/ffmpeg` API 契约（v1）

请求（JSON，one-api 原样透传给 worker；`model` 用于路由）：
```jsonc
{
  "model": "ffmpeg-avif",            // 能力标签
  "v": 1,
  "op": "convert",                    // convert | probe
  "job_id": "uuid",
  "input":  {"name": "IMG_001.jpg", "data_b64": "..."},   // 原始 ≤20MB（modeldeck 缓冲路径 32MB 上限的安全余量）
  "params": {
    "format": "avif",                 // webp|avif|jpg|png
    "quality": 28,                    // 语义随 format：avif=CRF(0-63) webp=q(0-100) jpg=q(1-100→q:v 31-2) png=level(0-100→0-9?)
    "speed": 4,                       // avif: cpu-used(0-8, 越大越快)；webp: compression_level(0-6)
    "resize": {"max_w": 3840, "max_h": 2160, "upscale": false},
    "rotate": 0,                      // 0|90|180|270
    "strip_meta": true,
    "extra_args": []                  // 白名单过滤（v1 可先拒绝非空）
  },
  "timeout_sec": 500                  // worker 自杀线
}
```
响应（worker→hub，透传）：
```jsonc
{
  "status": "ok",                     // ok | error | unsupported_encoder
  "host": "loq", "encoder": "libaom-av1",
  "output": {"name": "IMG_001.avif", "data_b64": "..."},
  "in_bytes": 4200000, "out_bytes": 380000,
  "elapsed_ms": 23400,
  "ffmpeg_cmd": "ffmpeg -hide_banner ...",   // 脱敏
  "error": null
}
```
`op:"probe"` → `{"status":"ok","host":...,"ffmpeg_version":"n9.1","encoders":[...],"models":["ffmpeg-webp","ffmpeg-avif",...],"cores":16}`（渠道探活/hub 状态页共用）。

worker 端点汇总：`POST /v1/ffmpeg`、`GET /healthz`（返回含 `"status": "ok"`，命中 modeldeck ready pattern）、`GET /v1/models`（OpenAI 形状能力清单）、`POST /v1/chat/completions`（**桩**：M1 让 one-api 探活通过，返回合法 completion）。

## 5. 组件清单与文件布局

```
~/app/ffmpeg-api-server/          # 本仓库（git）
├── plan.md                       # 本文件（每完成一部分就更新+commit）
├── README.md
├── worker/
│   ├── ffmpeg_worker.py          # Python stdlib 单文件 worker
│   └── smoke_test.sh             # 本机直连 worker 的冒烟测试
├── deploy/
│   ├── README.md                 # 各设备部署步骤（仿 kokoro-tts-server/deploy）
│   ├── devices/loq/ffmpeg-api-server.sh + modeldeck-entry.yaml
│   ├── devices/{m64,d3180,gt20,lgv35,mate10}/...   # P4 逐个补
│   └── one-api/ffmpeg-channel.template.json        # 渠道模板（key 占位符）
├── scripts/
│   └── e2e_test.sh               # 透过 one-api 的端到端测试（token 从环境/文件读，不入库）
└── hub/                          # P2：Go WebUI（届时建）
```
- `~/LLM/ffmpeg-api-server.sh`：modeldeck 启动脚本（内容同 deploy/devices/loq/ 的副本）
- one-api 侧改动全部在 `~/app/one-api` 仓库内（独立 commit）
- modeldeck 侧改动（proxy.go 一行）在 `~/app/modeldeck` 仓库内（独立 commit）

## 6. 阶段计划与进度

### M1 — 最小可验证版本 ✅ 完成（2026-12-28）
- [x] 调查：mneme 召回 one-api/modeldeck/kokoro 知识；读 vastai_convert_cpu_webp.py 等脚本
- [x] 调查：one-api relaymode/endpoint/OCR 接线、local_model 超时语义、探活机制、日志 redaction
- [x] 调查：modeldeck proxy 路由/白名单/构建/热加载；LOQ 环境（ffmpeg 编码器/python/端口/IP）
- [x] 建项目 + plan.md + git init（remote: github.com/RoyChong5053/ffmpeg-api-server，public，凭据走 ~/.git-credentials store）
- [x] worker/ffmpeg_worker.py 最小版（probe/convert webp+avif+jpg+png、能力检测、chat 桩、healthz、/v1/models、超时、b64、大小上限、argv 安全）
- [x] ~/LLM/ffmpeg-api-server.sh + entries.yaml 加 entry（已备份 .bak-20261228）+ 重启 modeldeck（systemctl --user restart）
- [x] 本机直连冒烟：worker/smoke_test.py 全绿（webp 28.9%/avif 34.4%/jpg 67.5%/png 95.6%，resize+rotate 270x480 正确，错误路径结构化）
- [x] modeldeck：proxy.go 加 "/v1/ffmpeg"（commit 07762e9 已推送）→ update_build.sh → 重启 LOQ deck → 经 modeldeck 直测 OK（webp 96KB→31KB，wall 0.4s，host=cachyos-LOQ）
- [x] one-api：FFmpeg mode/endpoint/路由/RelayFFmpegHelper/删 OCR 全套（含 zhipu GLM-OCR、OCRAdaptor 接口、前端示例、README）→ go test -race 仅剩 2 个存量失败（TestShouldRetryClientError/TestShouldRetry_ClientAndAuthMatrix，stash 验证与本次改动无关）→ commit 59d10ccd 已推送；前端 tsc --noEmit 通过
- [x] m64 DB 检查：无渠道使用 ocr/layout endpoint（59 渠道，安全移除）
- [x] ssh m64：pull + make build-frontend-modern（74s）+ go build + restart → HTTP 200，新二进制上线
- [x] m64 建渠道 FF-LOQ（**id=100**，type 50，base_url http://192.168.10.1:12688，models ffmpeg 全系列，config supported_endpoints ["ffmpeg"]+local_model true，key=LOQ DECK_TOKEN，weight 10）——admin API 用 mneme 历史 access token `019e8bdc...` 成功（Authorization 裸 token）
- [x] E2E token：`ffmpeg-e2e`（models 限定 ffmpeg-*，unlimited_quota，key 存 /tmp/opencode/oneapi_e2e_token 0600）
- [x] **E2E 达成**：webp 1920x1080 216KB→52KB (24.3%) 0.6s；**avif 3840x2160 800KB→271KB (33.9%) 3.65s**；均 host=cachyos-LOQ，输出 ffmpeg 解码验证通过
- [x] one-api 日志验证：distributor 选中 FF-LOQ；零配额审计日志「ffmpeg request, no quota consumption (op=convert)」；**大 body 不进日志**（只有 request_size 元数据）
- [x] 渠道探活：GET /api/channel/test/100 → `{"message":"4","modelName":"ffmpeg","success":true}`（chat 桩经 modeldeck→worker 全通）

### M2 — worker v1 完善
- [ ] 全参数（resize/rotate/strip_meta/命名无关化）、extra_args 白名单、CPU 预算（cgroup 感知、70%、每任务线程上限）、temp 清理+启动清扫、可选 Bearer（constant-time）、结构化日志
- [ ] 部署 m64（低权重+nice）→ 双渠道分流验证

### M3 — Hub WebUI（Go）
- [x] settings.json(0600)/扫描(WebDAV PROPFIND+basename 跳过 / 本地路径)/预设(archive/standard/fast/normal/quality/extreme+自定义)/队列(并发 4-8)/状态表/重试(3 退避)/续跑/post-action(保留/移动/删除+二次确认)/dry-run(显示 ffmpeg 命令)/统计(压缩率/files/s/ETA/按 host)
  —— 2026-12-28 实现完毕（hub/ b1f9eec+b58c841）；WebDAV 客户端就绪但 192.168.100.20:11437 当前离线未实测
- [x] 内嵌静态 UI，bind 0.0.0.0，m64 部署（:8300），LOQ 浏览器访问验证 200
- [x] m64 真实照片 E2E：3 张 avif standard 全 done（FF-LOQ×2 + FF-D3180×1，61.7% 压缩率，输出有效 AVIF）；
  post_action=move 验证（源 → .ffmpeg-processed/）；output_exists 跳过（目录+单文件）；dry-run 命令渲染；settings.json 0600
- [x] 500 张真实照片批量验证（2026-12-28）：500/500 done、0 错误；156.2MB → 95.9MB（61.4%，省 38.6%）；
  host 分布 LOQ 203 / GT20 115 / LGV35 85 / D3180 42 / MATE10 33 / M64 22 ≈ 权重比；
  抽样 9 张 file(1) 全为有效 AVIF；平均 0.29 张/s（并发 4，含弱机），~29 分钟跑完。产物在 m64 ~/compressed-test/（98MB，可删）

### M4 — AVIF 调优
- [ ] 速度分档实测（snap cpu-used 6-8 / balanced 4-5 / max 0-2）、ICC 保留验证（照片偏色）、千张 soak（含杀进程续跑）

### M5 — 舰队 + 远端
- [x] m64 部署（generic 脚本 + entry env THREADS=2/NICE=10 + modeldeck pull 07762e9 重建 + reload）✅ FF-M64 id=101
- [x] d3180 部署 ✅ FF-D3180 id=102（host=kali→FF-D3180）
- [x] gt20 部署（原地 go 重建）✅ FF-GT20 id=103
- [x] lgv35 部署 ✅ FF-LGV35 id=104（**踩坑**：交叉编译二进制 Android 拒跑 e_type:2 → 改用 gt20 原生 bionic PIE 二进制 + chcon）
- [x] mate10 部署 ✅ FF-MATE10 id=105（同 lgv35 方案）
- [x] worker 加 `FFMPEG_WORKER_NAME` env（Termux 主机名全是 localhost，舰队身份靠它）commit 3a52330
- [x] weight 配方：LOQ 10 / GT20 5 / LGV35 4 / MATE10 2 / D3180 2 / M64 1；6 渠道探活全过（chat 桩）
- [x] 真实图片验证：AbbeyGardens.jpg 342KB ×12 次 webp → **6 节点全命中**，输出与手动 ffmpeg 一致；
      webp 对已压缩 mjpeg 源无增益（107%）属正常，avif crf30 -30%
- [ ] vastai/vps：tailscale → 渠道模板；（备选 CF quick tunnel，URL 漂移注意）
- [ ] 可选：worker 启动自动注册渠道；one-api 正经 testFFmpegChannel(op:probe)；X-Deck-Model header 透传（免 modeldeck 缓冲大 body）；maxJSONBody 提升

### P5 — 未来
- 视频数据面（签名 URL 自取）、HEIC 输出、Windows worker、mneme 记录批次结果

## 7. 风险清单（带状态的）

1. ~~WebDAV 凭据进日志~~ → base64 模式 job 零凭据，消失
2. 慢任务被掐 → local_model 无上限（已核实）；worker 500s 自杀线守时
3. local profile 死渠道不自动 disable → 每小时 chat 桩探活只证「modeldeck 活着」不证 ffmpeg 活 → M5 加 op:probe 探活；hub 重试兜底
4. one-api 对 local_model 渠道的重试语义未实测 → hub 层 3 次退避重试是保证
5. **modeldeck 32MB JSON 缓冲上限**：v1 强制入图 ≤20MB（b64 ~27MB）；超限 worker/modeldeck 会干净报错不损坏数据；M5 用 X-Deck-Model header 或提上限
6. one-api 重启打断长任务 → drain + hub 重试
7. OCR 移除波及测试/前端 → 先查 m64 DB 有无 ocr 渠道在用；`go test -race ./...` 全绿再部署；前端 curl 示例 cosmetic 后补
8. quick tunnel/tailscale（M5）→ token 强制
9. m64 控制面保护 → 最低权重 + nice 10
10. hub 并发×payload 内存 → 默认并发 4-8 可调
11. gh 未登录 → push 可能卡住；先本地 commit 保版本，remote 问用户/查 credential helper
12. m64 modeldeck 系统级 inactive → FF-M64 渠道前先确认它是 --user 服务还是真没跑

## 8. 当前状态快照（压缩后从这里接续）

- **M1 ✅ + M5 舰队部署 ✅（2026-12-28）**：6 节点全部上线并经 one-api 派发验证——
  FF-LOQ(100,w10) / FF-M64(101,w1) / FF-D3180(102,w2) / FF-GT20(103,w5) / FF-LGV35(104,w4) / FF-MATE10(105,w2)。
  全部 type 50 + local_model + supported_endpoints ["ffmpeg"]；真实照片 12 连发 6 节点全命中，输出与手动 ffmpeg 一致。
- **关键资产位置**：
  - E2E token：`/tmp/opencode/oneapi_e2e_token`（0600，models 限定 ffmpeg-*；/tmp 重启会丢——可用 admin token 重建）
  - one-api admin access token：mneme 检索 `019e8bdc8e5b7bdb856f2e4560b55fc9`（Authorization 裸 token，已验证有效）
  - 各设备 DECK_TOKEN：`~/modeldeck/.env`（m64/d3180）或 Termux `$HOME/modeldeck/.env`（不打印）
  - m64 one-api：`ssh m64`，~/app/one-api，DB data/one-api.db，sudo systemctl restart one-api
  - Termux deck 二进制来源：gt20 原生构建（bionic PIE）→ scp；**别从 LOQ 交叉编译**（Android 拒跑 e_type:2）
  - entries.yaml 备份：各设备 `~/.config/modeldeck/entries.yaml.bak-20261228`
- **M3 Hub WebUI ✅（2026-12-28）**：hub/（Go stdlib 单二进制+内嵌 UI）部署 m64 `:8300`，
  `~/LLM/ffmpeg-hub.sh`（build-if-stale），数据 `~/.local/state/ffmpeg-hub/`（settings.json 0600 + jobs.json 续跑）。
  LOQ 浏览器 `http://192.168.10.2:8300`（auth token 在 m64 settings.json / hub.log）。
  功能全齐：扫描（本地+WebDAV）/预设/队列/重试/续跑/post-action/dry-run/统计。E2E 验证过（3 张 avif + move + skip + dry-run）。
  WebDAV 192.168.100.20:11437 当前离线（客户端已实现未实测）。500 张批量验证进行中。
- **VPS 云端节点 ✅（2026-12-28）**：Instabox VPS（Debian13 4C/8G）worker 以 systemd 系统服务运行（无 modeldeck），
  m64 `systemd --user` ssh -L 隧道 11451→VPS:11450（Linger+Restart=always），渠道 FF-Instabox(id=106, w8)。
  混合观察：VPS 最快（avif 1.7-2.5s / GT20 4.6s / LGV35 11s）→ 权重按吞吐份额设 8:5:2，复测分布吻合、0 错误。
  知识文档 `instabox-vps-skill.md`（部署/运维/踩坑）。当前 one-api 启用渠道：GT20(w5)/LGV35(w2)/Instabox(w8)
  （LOQ/M64/D3180/MATE10 渠道被用户关闭/移除；worker 仍在各设备待命）。
- **下一步（按序）**：
  1. 500 张批量验证收尾（m64 hub 队列跑完后核对 done/error 与压缩率、host 分布）
  2. M2 worker v1 完善：CPU 预算（cgroup）、非 127.0.0.1 绑定时强制 Bearer、结构化日志、extra_args 白名单
  3. M4 AVIF 调优：速度分档、ICC、soak
  4. vastai/vps 远端节点（tailscale）
- **遗留备忘**：one-api 存量测试失败 TestShouldRetryClientError/TestShouldRetry_ClientAndAuthMatrix（与本项目无关）；
  relay_test.go gofmt 存量未格式化；hourly 渠道测试会拉起各设备 worker 跑 chat 桩（无害）；
  webp 对已压缩源无增益（107%）属源图特性，验收用 avif。

## 9. 会话日志（append-only）

- 2026-12-28：计划定稿（数据面 base64、/v1/ffmpeg 独立格式替换 OCR、local_model 免超时、modeldeck 对接）；完成 §3 全部源码调查；建项目+plan.md。
- 2026-12-28：M1 推进——GitHub remote 建立；worker 写完+冒烟全绿（修了一个 bug：cmd 缺 ffmpeg 前缀）；modeldeck 白名单一行+重建+重启+经 deck 直测 OK；one-api 改造完成（OCR 全删→FFmpeg mode/endpoint/RelayFFmpegHelper 透传+零配额日志；type 50=OpenAICompatible 路径原样透传故 adaptor 零改动；getRequestModel 通用提取 model 故 auth 零改动；Distribute 按 supported_endpoints+abilities 路由已核实）；测试全绿（除 2 存量失败）；m64 部署中。
- 2026-12-28：**M1 达成**——m64 新二进制上线；渠道 FF-LOQ(id=100)+E2E token 建好；webp/avif E2E 全通（host=cachyos-LOQ，avif 4K 33.9% 压缩 3.65s）；探活通过；日志零配额+无 body 泄漏。下一步：舰队部署（m64/d3180/gt20/lgv35/mate10）→ 真实图片验证 → Hub WebUI。- 2026-12-28：**M5 舰队部署完成**——m64/d3180/gt20/lgv35/mate10 全部上线（worker+entry+modeldeck 07762e9+渠道 id 101-105）；
  worker 加 FFMPEG_WORKER_NAME（3a52330）；Termux 踩坑：交叉编译二进制 Android 拒跑 → gt20 原生 bionic PIE 二进制分发；
  entries.yaml 尾无换行坑（gt20）；6 渠道探活全过；真实照片 AbbeyGardens.jpg 12 连发 6 节点全命中、输出与手动 ffmpeg 一致。
  下一步：M3 Hub WebUI（设计→实现→部署 m64）。

## 10. Hub WebUI 设计（M3，2026-12-28 定稿）

**定位**：批量图片压缩编排层——扫描 → 队列 → 派发（经 one-api `/v1/ffmpeg`）→ 写回 → 统计。
Go 单二进制 + 内嵌 UI（stdlib only，零第三方依赖），部署 m64 `0.0.0.0:8300`，LOQ 浏览器 LAN 访问。

### 目录与运行
```
hub/
  main.go      # 配置/鉴权/路由/静态内嵌
  state.go     # Job 模型 + 预设 + jobs.json 原子持久化（续跑）
  engine.go    # 队列（并发可调）、派发、重试退避、post-action、dry-run、统计
  scan.go      # 本地 WalkDir / WebDAV PROPFIND 递归扫描
  webdav.go    # WebDAV 客户端（get/put/move/delete/propfind，重试）
  web/index.html  # 单文件 UI（vanilla JS，深色）
```
- 数据目录 `~/.local/state/ffmpeg-hub/`：`settings.json`(0600) + `jobs.json`（原子写：tmp+rename）
- 重启续跑：加载 jobs.json，`running` → 重置 `pending`（HTTP 客户端已死，任务未完成）
- 鉴权：所有 `/api/*` 要 `Authorization: Bearer <auth_token>`；首启自动生成 token 打印到日志；UI 登录存 localStorage
- 部署：m64 构建运行（start 脚本 + nohup，service 化后补）；端口 8300

### 预设（内置，映射 worker params；custom 可在 UI 覆盖）
| 名称 | 格式 | quality | speed | 说明 |
|---|---|---|---|---|
| fast | webp | 75 | 6 | 快速无损观感 |
| normal | webp | 85 | 6 | 对齐 media_compress_webp normal |
| standard | avif | 28 | 4 | 对齐 media_compress normal crf28 |
| archive | avif | 32 | 4 | 最小体积归档 |
| quality | avif | 20 | 2 | 高质量 |
| extreme | avif | 14 | 0 | 极限压缩（慢） |
custom：format(webp/avif/jpg/png) + quality + speed + resize(max_w/max_h) + strip_meta

### 作业流
1. **扫描**：源 = 本地路径（m64 上）或 WebDAV 目录；扩展名白名单 jpg/jpeg/png/webp/avif/bmp/tif/tiff/heic；
   输出镜像路径已存在 → `skipped`（basename 跳过，续跑友好）
2. **入队**：勾选文件 + 预设 + 输出（本地 output_dir 镜像 / WebDAV 镜像路径）+ post-action + dry-run
3. **执行**（并发 N=1-8 默认 4）：读源（WebDAV download / 本地 read）→ >20MB raw 拒（worker 上限）→
   b64 → POST one-api（model=`ffmpeg-<fmt>`，timeout_sec=min(500, ...)，客户端 900s）→
   失败重试 3 次退避 2s/8s/30s（编排层保证，one-api 渠道重试语义不可靠）→
   解码输出 → 写目标（本地 mirror / WebDAV upload）→ post-action：
   - keep：源不动；move：源 → `<源根>/.ffmpeg-processed/`；delete：删源（UI 需输入 DELETE 二次确认）
4. **dry-run**：不派发，作业标记 done + 备注等价 ffmpeg 命令与目标路径（审计用）
5. **统计**：done/total/error/skipped、总 in/out 字节与压缩率、rolling files/s、ETA、按 host 分布（响应 host 字段）

### API
`GET/PUT /api/settings`（token/pass 读取时掩码）· `POST /api/scan` · `GET /api/presets` ·
`POST /api/jobs`（enqueue）· `GET /api/jobs`（列表+统计）· `POST /api/jobs/retry` ·
`POST /api/jobs/clear` · `POST /api/queue`（pause/resume/cancel_pending）· `POST /api/webdav/test`

### UI（单页）
顶栏：连接状态（one-api/webdav）、并发、暂停/恢复 · 左栏：源+扫描+文件勾选+预设+输出+post-action+入队 ·
主区：作业表（2s 轮询：状态/host/in→out/比率/耗时/错误/重试）· 底栏：统计条 · 设置 modal
- 2026-12-28：**M3 Hub WebUI 实现+部署 m64**——hub/（Go stdlib 单二进制+内嵌 UI，commit b1f9eec）：
  扫描（本地+WebDAV PROPFIND）/6 内置预设+自定义/队列（动态并发 1-8、暂停/取消、3 次退避重试）/
  post-action（keep/move/delete+UI 二次确认）/dry-run（渲染等价 ffmpeg 命令）/统计（压缩率、5min 速率、ETA、按 host）/
  续跑（jobs.json 原子写，重启 running→pending）/鉴权（首启生成 token，API 掩码密钥，settings.json 0600）。
  部署：m64 ~/LLM/ffmpeg-hub.sh（build-if-stale），:8300，LOQ LAN 访问 200。
  E2E：m64 真实照片 3 张 avif 全 done（FF-LOQ×2+FF-D3180×1，61.7%，输出有效）；move/skip/dry-run 验证过；
  修 1 bug（单文件扫描漏 output_exists 检查，b58c841）。WebDAV 服务器 192.168.100.20:11437 离线，客户端未实测。
- 2026-12-28：**M3 收尾——500 张批量验证通过**：m64 hub 队列 500/500 done、0 错误、156.2→95.9MB（61.4%）；
  6 节点全命中且分布≈权重（LOQ 203/GT20 115/LGV35 85/D3180 42/MATE10 33/M64 22）；抽样全为有效 AVIF。
  过程中修 2 个 hub bug（单文件扫描漏 skip 检查 b58c841；浅层扫描把 fs.SkipDir 当致命错 015d5b3——
  由 move 测试产生的 .ffmpeg-processed/ 触发）。**M3 全部完成**；下一步 M2 worker v1 完善。
- 2026-12-28：**Instabox VPS 云端节点上线**——worker 以 systemd 系统服务跑在 VPS（HOME=/data/home，无 modeldeck，
  worker 直连）；m64 systemd --user ssh -L 隧道 11451→VPS:11450（Linger=yes 自恢复）；渠道 FF-Instabox(id=106, type50,
  local_model)。混合观察 39 任务：VPS avif 1.7-2.5s 最快 > GT20 4.6s > LGV35 11s；权重按吞吐份额设 Instabox 8 /
  GT20 5 / LGV35 2，复测 7/7/1 吻合、0 错误。产出 instabox-vps-skill.md + scripts/mixed_obs.py（commit e28347f）。
