# instabox-vps-skill —— Instabox VPS 云端转档节点部署与运维

> 2026-12-28 实测整理。把 ffmpeg-api-server worker 部署到 Instabox VPS，
> 经 m64 ssh -L 隧道接入 one-api 舰队，与本地 Termux 节点混合派发。

## VPS 概况

| 项 | 值 |
|---|---|
| 登录 | `ssh -p 2222 ibssh_hfnjhthezc2jaghn7bwmyvq3fi@ssh.instabox.sh` |
| 用户/HOME | `user` (uid 1000)，**HOME=/data/home**（不是 /home/user！），sudo 免密 |
| 系统 | Debian 13 (trixie)，内核 6.18-instabox，4C / 8GB / 16G 盘 |
| ffmpeg | 7.1.6（`sudo apt-get install -y ffmpeg`），libaom-av1/libwebp/mjpeg/png 全有 |
| 初始化 | `~/.ssh` 为空也能 key 登录（instabox 平台层注入）；sshd 允许端口转发 |

## 架构（与本地节点的差异：无 modeldeck，worker 直连）

```
one-api (m64:3000) ──> 渠道 FF-Instabox (id=106, type 50)
                          base_url http://127.0.0.1:11451   ← m64 本地隧道口
                          key = worker Bearer token
                              │
                    m64: systemd --user ffmpeg-instabox-tunnel.service
                    ssh -p 2222 -N -L 127.0.0.1:11451:127.0.0.1:11450 \
                        ibssh_...@ssh.instabox.sh   (Restart=always, Linger=yes)
                              │ ssh 隧道（加密）
                              ▼
VPS: systemd 系统服务 ffmpeg-worker.service
     EnvironmentFile=/data/home/ffmpeg-worker.env (0600: NAME/TOKEN/THREADS)
     ExecStart=/data/home/LLM/ffmpeg-api-server.sh  → worker 127.0.0.1:11450
```

要点：
- worker 自带 `/v1/ffmpeg` + `/v1/chat/completions` 桩 + Bearer 鉴权（`FFMPEG_WORKER_TOKEN`），
  **不需要 modeldeck**——one-api 渠道直接打隧道口。`local_model:true` 免 120s relay 上限。
- worker 只绑 VPS 的 127.0.0.1；对外只有 ssh 隧道，公网零暴露。
- token 存放：VPS `/data/home/ffmpeg-worker.env`(0600)；LOQ 侧副本 `/tmp/opencode/instabox_worker.env`。
- m64 的 ssh key（`~/.ssh/id_rsa.pub`）已加入 VPS `~/.ssh/authorized_keys`。

## 部署步骤（复现）

```bash
# 1. VPS 上
sudo apt-get install -y ffmpeg
git clone https://github.com/RoyChong5053/ffmpeg-api-server.git ~/app/ffmpeg-api-server
mkdir -p ~/LLM && cp ~/app/ffmpeg-api-server/deploy/devices/generic/ffmpeg-api-server.sh ~/LLM/ && chmod +x ~/LLM/ffmpeg-api-server.sh
# 2. VPS：生成 token 写 /data/home/ffmpeg-worker.env（FFMPEG_WORKER_NAME=FF-Instabox / TOKEN / THREADS=4）
# 3. VPS：/etc/systemd/system/ffmpeg-worker.service（User=user, EnvironmentFile, Nice=10, Restart=always）
sudo systemctl daemon-reload && sudo systemctl enable --now ffmpeg-worker
curl -s http://127.0.0.1:11450/healthz   # {"status":"ok","host":"FF-Instabox",...}
# 4. m64：把 m64 pubkey 加进 VPS authorized_keys；建 ~/.config/systemd/user/ffmpeg-instabox-tunnel.service（见上）
systemctl --user enable --now ffmpeg-instabox-tunnel
# 5. one-api：POST /api/channel/（模板 deploy/one-api/ffmpeg-channel.template.json，
#    base_url=http://127.0.0.1:11451，key=worker token，models=5 个 ffmpeg-* 标签）
# 6. 验证：GET /api/channel/test/106 → "4"
```

## 实测性能与 weight 设定（2026-12-28，avif crf28 speed4，1080p 342KB 照片）

| 节点 | 硬件 | 编码均值 | 相对吞吐 | 建议 weight |
|---|---|---|---|---|
| FF-Instabox | VPS 4C x86 现代核 | **1.7~2.5s**（稳态 1.65s） | 1.0× | **8** |
| FF-GT20 | Termux 8C aarch64 | 3.5~6.5s（均值 4.6s） | 0.55× | 5 |
| FF-LGV35 | Termux 6C 老 U | 6.7~12.3s（均值 11s） | 0.23× | 2 |

**weight 原则：权重 ∝ 吞吐份额 = (1/平均耗时) 归一化**。one-api 是加权随机分发，
weight 占比 ≈ 任务占比；按吞吐分配能让总墙钟时间最小化。
实测 8:5:2 → 15 连发分布 7/7/1（目标 53%/33%/13%，小样本波动正常），0 错误。

注意：
- VPS 隧道有 ~2.5s 固定开销（LOQ→one-api→隧道→VPS 往返 + base64 传输），
  小图/快节点时占比明显；大图编码占主导时无所谓。
- VPS 与 Termux 的 libaom 版本不同（7.1.6 vs 9.1）→ 同参数输出字节数略异
  （258387 vs 257306），都有效；对压缩率验收无影响。
- VPS 是共享云实例：持续大负载可能遇 CPU  throttling；渠道保留 hourly 探测 +
  hub 重试兜底。若 VPS 变慢，把 weight 调回本地节点即可（一条 PUT）。
- 输出尺寸差异属正常，别拿字节数判断节点故障。

## 运维速查

```bash
# VPS worker
ssh -p 2222 ibssh_...@ssh.instabox.sh 'systemctl status ffmpeg-worker --no-pager | head -5'
ssh -p 2222 ibssh_...@ssh.instabox.sh 'sudo journalctl -u ffmpeg-worker -n 20'
# m64 隧道
ssh m64 'systemctl --user status ffmpeg-instabox-tunnel --no-pager | head -5'
ssh m64 'curl -s http://127.0.0.1:11451/healthz'
# 渠道开关/权重（one-api admin）：PUT /api/channel/ 带完整 channel 对象（先 GET 再改再 PUT，别发部分字段）
# 混合派发观察：python3 scripts/mixed_obs.py <图片> <N>   （记录每任务 host/耗时/分布）
```

## 踩坑记录

1. **VPS HOME 是 /data/home**：按 /home/user 写文件会 FileNotFoundError。
2. **pkill -f 自匹配**：ssh 远程命令行里含模式字符串时 `pkill -f "ffmpeg-hub"` 会杀掉自己的 shell
   （exit 255 无输出）。用 `pkill -f "[-]L 11451"` 括号技巧，或 `fuser -k <port>/tcp` 按端口清杀。
3. **隧道服务 bind 冲突**：临时 `ssh -f -N` 隧道占着 11451 时，systemd 服务因 ExitOnForwardFailure
   进重启循环显示 inactive——先 `fuser -k 11451/tcp` 再 `systemctl --user restart`。
4. **one-api 渠道测试路由是 GET** `/api/channel/test/:id`（POST 404）。
5. **one-api 渠道更新要发完整对象**：先 GET 列表取完整 channel JSON，改字段后整体 PUT，
   只发 `{"id":..,"weight":..}` 会把其他字段清空。
6. m64 已有 Linger=yes，`systemctl --user` 服务重启后自恢复；VPS 是系统级 systemd，同样 enable 即自恢复。
