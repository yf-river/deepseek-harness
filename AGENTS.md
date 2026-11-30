# ChainWeaver Studio 门户

Go 单二进制 + 原生 HTML/CSS/JS 的门户，把 ChainWeaver 各站点收敛成一个入口。
本文件是本仓库的唯一作业规则；与上级 `/data/ida/ai/AGENTS.md` 冲突时以本文件为准。

## 仓库与远端

| 用途 | 地址 |
|---|---|
| 开发与发布用的仓库（本目录） | `/data/ida/ai/chainweaver-studio`，分支 `dev` |
| 开发分支远端 | `origin` = GitHub `yf-river/deepseek-harness`（本仓库从 DSH fork，历史仅作参考，不要整仓推） |
| 项目独立远端（交付用） | `git@git.code.tencent.com:yunfeihu/chainweaver-studio.git`，分支 `main` |

**只改 `dev` 分支。** `main`（工蜂）是交付快照，由 `git archive` 导出当前提交重建，不带 DSH 历史。

## 铁律

1. **发布只走 `./deploy/release.sh`。** 它会先检查工作区干净、且 `HEAD == origin/dev`，不满足直接退出。
   不要手动 scp 二进制、不要 ssh 上去改文件、不要在远端 `git pull`。
2. **改动必须先 commit 并 push 到 `origin dev`，才能发布。** 脚本用 `git archive HEAD` 打包，
   没推送的改动不会被带上。
3. **发布前要用户明确确认。** 用户没点头不发生产。
4. **`web/` 通过 `go:embed` 编进二进制。** 改任何 HTML/CSS/JS 都必须重新 `go build` 并重启服务，
   否则访问到的还是旧代码——本地调试和线上发布都是这样。
5. **UI 改动必须先量再交。** 起本地实例 → `preview_page` → `check_design` 到 0 问题 → 部署 → 线上复测。
   不接受「看起来还行」，要报数字。

## 环境

| 项 | 值 |
|---|---|
| 线上 | `http://192.168.40.247:18090`（systemd `chainweaver-portal`） |
| 线上安装目录 | `/opt/chainweaver-portal`，配置 `/opt/chainweaver-portal/config/sites.yaml` |
| 线上版本标记 | `/opt/chainweaver-portal/REVISION`（内容为发布时的 commit sha） |
| 线上系统 | Kylin Linux V10 x86_64，**无 node/npm**，Go 在 `/usr/local/go/bin/go` |
| 本地调试端口 | `127.0.0.1:18090` |

## 本地调试

```bash
# 编译并起本地实例（改完静态文件必须重新 build）
go build -o /tmp/cwp-local .
/tmp/cwp-local -listen 127.0.0.1:18090 -config config/sites.yaml
```

起之前先确认端口没被占，否则测到的是旧进程：

```bash
ss -tlnp | grep :18090          # 有输出就先 kill 掉对应 pid
curl -s http://127.0.0.1:18090/assets/styles.css | wc -c   # 确认是新内容
```

> 静态资源实际路径是 `/assets/styles.css`，不是 `/styles.css`。

## 发布流程

```bash
./deploy/release.sh --check      # 只检查是否已全部推送
git push origin dev
./deploy/release.sh              # 打包 → scp → 远端构建 → 安装 → 重启 → 冒烟
```

脚本做的事（`deploy/release.sh`）：

1. 校验工作区干净 + HEAD 已推送
2. `go vet` + `go test`
3. `git archive` 打源码包（约 400KB，不含 `.git`）传到 40.247
4. 远端用 `/usr/local/go/bin/go` 构建
5. 备份旧二进制 → 替换 → 铺配置 → 写 `REVISION` → `systemctl restart` → 冒烟 5 个端点

**为什么不用远端 git clone**：本仓库 fork 自 DSH，`.git` 有 383MB、25924 个提交，
且 40.247 访问 GitHub 会 Connection reset。传源码包稳定且快。

## UI 作业规则

写任何交互控件前，先读 `/root/.dsh/skills/ui/references/components.md`：

- **不许直接上原生控件**（`<input type="time">`、`<select>`、原生 checkbox、`number` 带上下箭头）。
  选时间就是「按钮显示当前值 + 点开面板」，选择就是「同款按钮 + 浮层」。
- 小标签统一 `min-height: 24px` + `line-height: 1` + 左右 `8–10px`。用上下 `padding: 2px` 配
  `line-height: 1.6` 会让 12px 字顶到边框，这是最容易犯的错。
- 一屏内字号不超过 6 种：`12 / 13 / 15 / 17 / 22`。
- 内容列最大宽度 1180，卡片间距 14，分组间距 24。

交付前：

```bash
python3 deploy/ui-audit.py       # 退出码非 0 即不通过
```

再用 `check_design` 量硬指标（对比度、点击区、溢出、裁切），`look_design` 看真实渲染。
**用 `look_design` 的 `selector` 只截问题那块**，不要用缩小的整页截图判断细节——2px 的紧凑在缩放后看不见。

## 已知的坑

| 坑 | 表现 | 原因 |
|---|---|---|
| 改了样式不生效 | 刷新后没变化 | `go:embed` 把 `web/` 编进二进制，必须重新 build |
| 本地测到旧版本 | `curl` 返回 200 但内容是旧的 | 旧进程占着端口，新二进制没起来。先 `ss -tlnp` 查 |
| 隐藏元素算位置出错 | 面板打开后位置偏、滚到底 | 隐藏元素 `getBoundingClientRect` 返回 0，据此算必错。可见后再量 |
| 浮层被裁一半 | 只显示上半截 | 祖先容器有 `overflow: hidden`。改成 `visible`，圆角交给子元素 |
| 列表首项贴顶 | 第一项永远不居中 | `scrollTop` 不能为负，列表要留上下内边距 |
| 标签压住文字 | `PARTIAL` 溢出到后面 | 表格/网格列宽写死，长的值撑出去。改 `auto` 按内容自适应 |

## 巡检机器人

代码在 `robot/` + `robot_run.go` / `robot_store.go` / `robot_history.go`。

| 数据 | 位置 |
|---|---|
| 设置（时间、收件人、开关、主流程） | `run/robot/settings.json` |
| 执行记录（批次、结果、耗时、错误） | `run/robot/robot.db`（SQLite，WAL 模式） |

- **备份要一起拷 `robot.db` + `robot.db-wal` + `robot.db-shm`**，只拷主库会丢最近数据。
- 批次结论三态：`PASS` 全过 / `FAILED` 确有流程失败 / `PARTIAL` 有流程没拿到结果（不等于失败）。
- 发信失败不影响批次结果，但错误会写进 `last_error`。
- **发信依赖 `wecom-cli`（npm 包 `@wecom/cli`），40.247 上没有安装，且该机无 node/npm。**
  所以线上所有批次都显示「发送失败」。要解决需装 Node + CLI（`wecom-cli init` 要用户本人输 Secret），
  或把发信改造成 HTTP 调外部服务。

## 结构

```
chainweaver-studio/
├── main.go                 配置加载、健康探测、路由、安全头
├── env.go / env_test.go    环境池接口
├── robot/                  巡检执行器、邮件、结论判定
├── robot_*.go              批次调度、运行记录、设置持久化
├── favicon.go              内嵌 SVG 图标
├── config/sites.yaml       站点清单（唯一真源，本地）
├── deploy/40.247/sites.yaml 线上专用配置（cwe 同机直读 state.json）
├── web/                    index.html / styles.css / app.js，编译期嵌入
├── deploy/release.sh       发布脚本
├── deploy/ui-audit.py      UI 自查
└── design/                 历次设计稿（s1/s2/s3 三个方向 + 修正版）
```

## 开工前

```bash
git -C /data/ida/ai/chainweaver-studio status --short --branch
git log --oneline -5
ssh 192.168.40.247 'cat /opt/chainweaver-portal/REVISION; systemctl is-active chainweaver-portal'
```

三者的 commit 应一致；不一致说明线上落后或有未推送改动。
