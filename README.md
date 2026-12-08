# palmdesk（掌控）

> **English summary.** Control a Windows PC from an Android phone. The PC grows a virtual monitor of exactly the phone's size, so the phone shows the desktop 1:1 instead of a shrunken 16:9 picture. Touchpad-style pointer or direct touch, the phone's own keyboard, two-finger scrolling that follows the fingers, and a keyboard rule that understands terminals (tuned for full-screen terminal programs such as Claude Code). Everything is self-hosted: a small Go server (pairing, signaling, TURN relay, app updates), a Go host for Windows, and a Kotlin Android app whose own code is hot-updated. Source-available under the **PolyForm Noncommercial License 1.0.0**: free for personal and other noncommercial use, no commercial use. The documentation is in Chinese.

用手机控制 Windows 电脑。和常见远程桌面不同的地方：

- **电脑为手机单独生成一块「手机尺寸」的屏幕**（虚拟显示器），手机上 1:1 显示，字不用放大就能看；折叠屏折叠、展开、横竖屏都跟着换尺寸。
- **像笔记本触控板一样操作**（手机上画光标），也可以切成触屏；手机键盘打的字直接进电脑；只有点中输入框才弹键盘。
- **为「在手机上用终端」专门打磨过**：双指滚动在终端里的全屏程序（如 Claude Code、vim）里连续顺滑；键盘规则能认出终端里的输入框和提示符行。
- **延迟低**：画面变了才出帧，屏幕变化到这一帧编码出来 26～47 ms（不含网络和手机解码），屏幕静止时不发任何数据；局域网最高 120 帧。
- **全部自己部署**：一台小 VPS 跑服务器（配对、转发连接信息、中转、App 更新），电脑和手机优先直连，连不上才走中转。服务器看不到画面和输入，配对码它也只见到前 3 位。

这个仓库公开的是**代码和做法**。每个难点是怎么解决的、为什么这么做、实测数字是多少，写在 [`docs/DESIGN.md`](docs/DESIGN.md)。

## 许可

[PolyForm Noncommercial License 1.0.0](LICENSE.md)：**个人使用、学习研究、其他非商业用途都可以**，可以修改和再分发（要带上协议和 `NOTICE` 里的版权声明）；**不允许商业使用**。严格说这是「源码可见」而不是 OSI 意义上的开源协议。

第三方部分各按自己的协议：见文末「第三方」。

## 组成

| 部分 | 位置 | 说明 |
|---|---|---|
| 服务器 | `cmd/server`（Go，Linux） | 配对、转发连接信息（WebRTC 的 offer/answer/候选由发送方签名；协议 9 起手机的连接请求和结束也签名；哪些没签、从什么时候起服务器冒充不了已配对的手机，见「安全」）、TURN 中转、手机 App 的在线更新。一个二进制，一个端口（默认 3478，TCP+UDP），中转端口 49160–49200/udp |
| 电脑端 | `cmd/host`（Go，Windows 10/11） | 虚拟显示器、FFmpeg 采集 + 硬件编码、WebRTC（pion）、鼠标/触摸/键盘注入、窗口和桌面图标管理。以计划任务在登录后运行，数据在 `C:\ProgramData\palmdesk`（只有 SYSTEM 和管理员能进，见「安全」） |
| 手机端 | `android/`（Kotlin，手写 View，没有界面框架） | 外壳 `app`（装一次）+ 接口 `api` + 内核 `core`（全部自己的代码，一个约 390 KB 的 dex，在线热更新，不用重装） |
| 发布工具 | `cmd/publish` | 用发布密钥签名，把内核和 APK 传到自己的服务器 |
| 测试工具 | `cmd/phonetest`、`cmd/sigtest`、`tools/testing/` | 模拟手机、服务器自测、模拟器上的端到端脚本、滚轮记录器等 |
| 内部包 | `internal/` | `host`（会话、码率、限速、滚动、键盘规则）、`win`（Win32/COM/DXGI）、`capture`（FFmpeg）、`proto`（消息和身份）、`pake`（SPAKE2）、`sigclient`、`netbind` |

## 自己部署

需要：一台有公网 IPv4 的 Linux VPS；一台 Windows 10/11 电脑（有能硬件编码的显卡最好：NVENC / AMF / QSV，否则退回系统自带的编码器）；一部 Android 8.0 以上的手机。构建需要 Go（版本见 `go.mod`）、JDK 17、Android SDK（compileSdk 36）和 Gradle 8.14。

服务器的地址和证书指纹**不写在源码里**，三个地方各自配置：电脑端（构建参数或 `config.json`）、App（`android/keystore/server.properties`）、发布工具（同一个文件）。`android/keystore/` 整个目录不入库。

### 1. 服务器

```sh
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o build/palmdesk-server ./cmd/server
# 把 build/palmdesk-server、deploy/palmdesk.service、deploy/install-server.sh 拷到服务器的 /tmp/palmdesk-deploy/，然后在服务器上（root）：
sh /tmp/palmdesk-deploy/install-server.sh 服务器的公网IP    # 只有第一次要给地址
journalctl -u palmdesk -n 20 | grep pin     # 记下证书指纹（pin），下面两步要用
```

`install-server.sh` 假定 systemd 和 UFW（Debian/Ubuntu）；别的环境自己放行 3478/tcp、3478/udp、49160–49200/udp。证书是服务器第一次启动时自己生成的自签名证书，客户端不信任任何 CA，只认这个指纹。地址记在 `/etc/palmdesk.env` 的 `PUBLIC_IP` 一行。脚本装完会删掉 `/tmp/palmdesk-deploy/`；以后更新服务器，照样把那三个文件（要换的话还有 `hosts`、`release.pub`）拷进去，运行 `sh /tmp/palmdesk-deploy/install-server.sh` 就行，不用再给地址（再给的话只换这一行，文件里别的不动）。

电脑端装好以后（ID 怎么看，见下一节第 5 步），把它的 ID 写进服务器的 `/var/lib/palmdesk/hosts`（一行一个）并重启服务：`hosts` 只在服务器启动时读，之后服务器只让名单里的电脑注册，名单外的被拒（服务器日志 `refused unknown host <ID> from …`）。没有这个文件时任何人都能把自己的电脑注册到你的服务器上，但服务器不给任何电脑和手机发中转（TURN）凭据、只给 STUN，要走中转的连接会失败（服务器启动时日志里有一行 `warning: no host allow list …`，电脑连上时有一行 `host <ID> (…) connected from …, without TURN relay …`）；否则你的服务器就成了任何人都能用的中转。确实要在没有名单时也开放中转（比如测试用的服务器），给服务器加启动参数 `-open`。

服务器自己限制连接数和消息量（每种连接的总数和每个地址的数目、未认证的连接多久要说话、每秒消息数等，见 `cmd/server/conns.go`、`hub.go`）。用的时候可能碰到的几条：同一个来源地址（IPv4 地址，或 IPv6 的 /48）最多 64 个会话，再多手机收到 `too-many-sessions`；每台电脑最多留 64 个已接受的会话，多了忘掉最旧的；发往一台电脑的消息积压到一半（32 条或 64 KB）就丢掉新来的，被丢的是配对、连接、解除配对的请求时手机收到 `host-busy`；下载时一分钟都收不下一次写出的数据（16～32 KB）的连接会被断开。手机连接时碰上这些上限，状态行显示（协议 9 起的内核）：`host-busy`「电脑太忙，没收到这次连接请求」，`server-busy`（全服务器的会话到了 4096 个）「服务器繁忙」，`too-many-sessions` 和 `too-many-connects`（一个手机连接上还没被电脑接受的连接请求到了 4 个）「服务器上的连接太多」，后面都接「，正在重连…」，照常自动重试；以前的内核显示「错误：」加代码。服务器回的全部错误码见 `cmd/server/hub.go` 里 `fail` 的注释。只说 HTTP/1.1。`deploy/palmdesk.service` 把 Go 运行时的内存目标设成 192 MiB（`GOMEMLIMIT`，systemd 的上限是 256 MB）；某台服务器要别的值，把 `GOMEMLIMIT=…` 写进 `/etc/palmdesk.env`，它优先，`install-server.sh` 也不会动它。第一次安装时 `/var/lib/palmdesk` 要等服务第一次启动才由 systemd 建出来：把 `hosts`、`release.pub` 和安装文件放在一起，`install-server.sh` 会等它建好再放进去、再重启一次服务，输出里有 `installed /var/lib/palmdesk/…` 就是放好了。

### 2. 电脑端

1. 装 FFmpeg（例如 `winget install ffmpeg`；要有 `ddagrab` 滤镜和显卡的硬件编码器）。
2. 虚拟显示驱动：见 [`third_party/vdd/README.md`](third_party/vdd/README.md)（驱动文件不在本仓库里，从上游下载）。
3. 构建，把自己的服务器写进去：

   ```powershell
   go build -ldflags "-H windowsgui -X palmdesk/internal/host.DefaultServer=wss://你的服务器:3478/ws -X palmdesk/internal/host.DefaultPin=上一步的pin" -o build\palmdesk-host.exe ./cmd/host
   ```

   `-H windowsgui` 不能省，否则计划任务启动时会弹出一个控制台窗口。不想用构建参数也行：第一次运行后编辑 `C:\ProgramData\palmdesk\config.json` 里的 `server` 和 `pin`，再重启电脑端。`server` 必须是 `wss://` 地址、`pin` 不能空，否则电脑端不连服务器，`host.log` 里有一行说明。
4. 放到 `C:\Program Files\palmdesk\`，装驱动，建一个登录后以最高权限运行的计划任务（管理员 PowerShell）：

   ```powershell
   $exe = 'C:\Program Files\palmdesk\palmdesk-host.exe'
   & $exe install-driver third_party\vdd
   Register-ScheduledTask -TaskName 'palmdesk-host' `
     -Action (New-ScheduledTaskAction -Execute $exe -Argument 'run') `
     -Trigger (New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME) `
     -Principal (New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType Interactive -RunLevel Highest) `
     -Settings (New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit 0 -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -MultipleInstances IgnoreNew)
   Start-ScheduledTask -TaskName 'palmdesk-host'
   ```

5. `C:\ProgramData\palmdesk\host.log` 里出现 `server: connected as <ID>` 就是连上服务器了。要写进服务器 `hosts` 的是这台电脑的 ID：在同一个管理员 PowerShell 里运行 `& $exe id`（直接读密钥文件，电脑端不用在跑；密钥在第 4 步运行 `install-driver` 时就有了）；`host.log` 里每次启动的那行 `palmdesk-host starting (protocol 9): 名字, id <ID>, …` 也带着它。服务器已经有名单、这台电脑不在上面时（比如再加一台电脑），它连不上：`host.log` 里反复出现 `server: server: "host-not-allowed"; retrying in …`，每次运行还有一行 `server: it does not let this PC in (host-not-allowed): add this PC's id <ID> to …`。照着把 ID 加进 `hosts`、重启服务器就行，电脑端一直在重试，不用动。

   电脑端每次启动都先检查数据文件夹：它或里面的东西属于别的账户、给了别人权限，或者是指向别处的链接，就拒绝启动。这时它自己的日志还不能写，原因只在 Windows 事件日志里（「应用程序」，来源 `palmdesk-host`；事件查看器会说找不到这个事件的描述，后面 `palmdesk-host cannot start: …` 那段就是原因）。把文件夹改名挪开、再启动电脑端，它会新建一个：密钥是新的，这台电脑的 ID 也跟着变（服务器有名单时，照上一段把新 ID 加进 `hosts`、重启服务器，否则连不上服务器），手机要重新配对；`config.json` 也从默认值重新开始，`server`、`pin` 不是构建时写进去的话要重新填，改过的别的设置（比如 `launchElevated`）也一样。

   电脑端在局域网上用 TCP 47393 等同一网段的手机。开着 Windows 防火墙时要给这个端口（或 `palmdesk-host.exe`）加一条入站放行规则，否则手机在家也要经服务器开会话（服务器得在线，也慢一点）。

### 3. 手机 App

1. 新建 `android/keystore/server.properties`：

   ```properties
   server=wss://你的服务器:3478/ws
   pin=服务器的pin
   ```

2. 更新用的发布密钥（只做一次）：`go run ./cmd/publish -genkey`，生成 `android/keystore/update-release.key`（私钥，自己保管，丢了就只能重装 App 换新密钥）和 `update-release.pub`（公钥，构建时打进 App；同时放到服务器的 `/var/lib/palmdesk/release.pub`，重启服务）。
3. 可选：自己的签名库 `android/keystore/palmdesk.jks` 和 `keystore.properties`（`storePassword`、`keyAlias`、`keyPassword`）。没有的话用 Android 的调试密钥签名，自己试用够了。
4. `gradle -p android :app:assembleRelease`，把 `android/app/build/outputs/apk/release/app-release.apk` 装到手机上。
5. 以后只改了内核（`android/core`）：把 `android/gradle.properties` 里的 `palmdesk.coreVersion` 加一，构建，然后 `go run ./cmd/publish -notes "说明"`，手机下次打开 App 时自己下载、验签、热更新。动了外壳、`api` 或依赖库才需要改 `versionCode` 并重装 APK。`go run ./cmd/publish -check` 只看服务器上现在是什么，不上传。更新清单是整个替换的：只发一项时把另一项写成 `-apk=` 或 `-core=`（沿用服务器上现有的，先验签、确认文件还在；Windows PowerShell 5.1 会把 `-apk ""` 的空串丢掉，`publish` 认得出来会停下），要撤下用 `-drop-apk` / `-drop-core`。服务器只接受签名时间比现有清单晚的清单：要让服务器上回到旧版本，把它重新发布一次（重新签名）就行。但已经装了新版本的手机不会跟着退回：手机只装版本号比正在用的大的内核、`versionCode` 比自己大的 APK；要让它们用回旧代码，得把旧代码加大版本号再发布。

### 4. 配对

电脑上（管理员）`palmdesk-host pair`，给出一个 10 分钟有效的 9 位配对码（输出里的 `code`、`spaced`），在 App 首页输入，一个码最多试 5 次。配好以后直接点连接。

- 输出里有 `warning` 时，是服务器 3 秒内没确认这个码：手机输进去不认的话，再开一个。有 `error` 而没有码时，看它说的原因；`phones.json` 坏了的时候就不开码（`host.log` 里是 `pairing: no code open: …`），要先修好它。
- 手机提示「电脑太忙，没收到这次配对，请稍后再试」：服务器没能把请求转给电脑（发往电脑的消息积压了），过一会儿再输一次。
- 手机在配对途中断开服务器、重连后重发同一个请求时，电脑照第一次回答，不算一次尝试（`host.log` 里是 `pairing: phone … sent its claim again: answered as before (no attempt used)`）。

在手机上解除配对时（会先弹确认框），电脑在线就一起删掉这台手机，电脑的 `host.log` 里有 `unpair: phone <ID> forgot this PC`。没能通知到电脑的话（电脑不在线、服务器说电脑太忙、或 8 秒没有回音），手机会在配对页上说是哪一种，并提示在电脑上运行 `palmdesk-host forget` 加旧 ID 的前 8 位。服务器回的确认只说明请求交给了电脑的连接，这时电脑恰好断线的话仍可能没收到：`palmdesk-host phones` 里还有这台手机，就照样 `forget` 掉。解除后手机会换一个新身份（新的密钥和 ID），旧身份签过的东西不能再拿来用，电脑上留下的旧记录也不能再用来连接，以后要重新配对。

## 手机上的操作

- 鼠标模式（默认）：单指滑动移动光标，轻点＝左键，双指轻点＝右键，双指滑动＝滚轮，长按后拖动＝拖拽，双指捏合＝在手机上放大画面。光标由手机自己画，形状跟随电脑。
- 触屏模式：点哪里就是哪里（Windows 收到的是真触摸）。
- 键盘：只有点中输入框才自动弹出；按键直接发到电脑（拼音选好字才发）。
- 底栏：应用、窗口（带缩略图）、键盘、快捷键（Ctrl/Alt/Shift/Win 可以和手机键盘组合：修饰键亮着时，手机键盘临时换成逐键输入，没有联想，中文输入法一般切到英文，用完自动换回）、画面（清晰度、帧率、缩放、声音）、结束。
- 画面左边缘：复制、粘贴、发送（照片/文件发到电脑「下载」里的 `掌控` 文件夹，一个文件最多 1 GB，并放进电脑剪贴板，可以直接粘贴；HEIC、WebP 等电脑不能当图片贴的格式，手机读得了就先转成 JPEG；太大的图片——文件超过 100 MB，或估计解码要 1.5 GB 以上内存——在电脑剪贴板里只放文件和路径，手机会提示文件位置已在电脑剪贴板）。
- 共用剪贴板（可关）：电脑上复制的文字推到手机，手机上复制的放进电脑剪贴板。哪份更新按复制的时间算：App 在后台期间两边都复制过的话，以后复制的为准，手机上后复制的会推给电脑，不被电脑那份盖掉（安卓 10 起 App 要回到前台、有了焦点 0.3 秒后才比）；两边都是协议 9 起时反过来也一样：两边的复制在路上交错时，电脑上后复制的不被手机较旧的那份盖掉，两边最后都是电脑上这份。电脑上应用标记为私密的复制（密码管理器）不推到手机；手机上标记为私密的只在点「粘贴」时过去，并在电脑上带「不进剪贴板历史、不上传云剪贴板」的标记。文字一条最多约 25 万字节（安卓的 WebRTC 一条消息最多 256 KiB）：手机上更大的提示「文字太大，请用「发送 → 文件」」；电脑上复制的太大时手机提示「电脑上复制的文字太大（… KB），没有同步到手机」，同一段文字只提示一次；超过 1048576（2^20）个 UTF-16 码元（约 105 万个汉字）的文字，电脑不读，每复制一次都提示（说「超过 1 MB」）。电脑剪贴板正忙、手机的文字放不进去时，手机提示「电脑剪贴板正忙，手机发来的文字没放进去，点「粘贴」时会再试」：点「粘贴」时电脑先再放一次，放进去了才粘贴；还放不进就这次不粘贴（剪贴板上还是电脑原有的内容），提示「电脑剪贴板仍忙，这次没有粘贴，请稍后再点「粘贴」」。电脑留着这段文字到最后一次没放进去之后 1 分钟；协议 9 起的手机之后点「粘贴」时还会重发自己的复制。
- 多行文字：手机键盘一次上屏的多行文字（语音输入、粘贴）在电脑上经剪贴板贴进去，贴完把原来的剪贴板放回；单行的直接按键。电脑剪贴板这时用不了（被别的程序占着、上面的东西存不全、前一次粘贴还卡着）就不贴，原剪贴板不动，手机提示「刚才的多行文字没有粘贴：电脑剪贴板用不了。请稍后再发，或去掉换行再发」。
- 电脑的声音可以传到手机（默认关）。

## 电脑端常用命令（管理员 PowerShell）

```powershell
$h = 'C:\Program Files\palmdesk\palmdesk-host.exe'
& $h pair            # 开一个配对码
& $h status          # 状态：有没有会话、手机是否在看、已发的帧数和字节数、显示器
& $h phones          # 已配对的手机
& $h forget ID       # 解除某台手机（ID 前 6 位以上）
& $h id              # 这台电脑的 ID（写进服务器的 hosts；直接读密钥，电脑端不用在跑；没有密钥时 install-driver 和电脑端都会新建）
& $h disconnect      # 断开手机，恢复电脑屏幕
& $h router-check    # 让正用流量连着的手机试一次：外面能不能直接连到这台电脑的 IPv6 地址
& $h selftest        # 自检（另有 selftest stream / latency / sound / term / desktop 等，见 cmd/host/main.go）
```

问正在运行的电脑端的命令（`pair`、`status`、`phones`、`forget`、`disconnect`、`router-check`）有时限：`status` 15 秒，其余 30 秒，等不到就报错退出（`the host did not answer within …: it may be stuck (see host.log)`）。

`status` 的输出里有 `phonesError` 时，是 `phones.json` 坏了：修好之前电脑端谁也不信任，也不开配对码、不 `forget`。

`config.json` 里另有一项 `launchElevated`（默认 `false`，改了要重启电脑端），见下面「安全」里打开程序的一条。

## 安全

- 每台设备有一对长期密钥（P-256），ID 是公钥 SHA-256 的前 16 字节。手机解除配对时换一对新的，ID 跟着变。
- 配对之后哪些消息有签名（ECDSA P-256，用配对时互相记住的公钥验）：WebRTC 的 offer、answer、候选，两端各签各的，经服务器和局域网都一样；手机在局域网上的连接请求（签在电脑当场给的随机数上）；协议 9 起，手机经服务器的连接请求（连同屏幕尺寸、帧率这些选项，带时间戳和一次性的会话号：和电脑时钟差两分钟以上、或 5 分钟内重复的都拒绝）和两条路上结束会话的 `bye`；手机的解除配对请求；电脑在局域网上的 hello（里面的版本号不在签名里），协议 9 起还有电脑在局域网上发的接受、拒绝、结束、出错。**没有签名的**：电脑经服务器回给手机的接受、拒绝、结束；服务器自己发的错误和「对方已断开」；两边报的名字。
- 防降级靠「首次信任」：一台手机第一次用签了名的请求开的会话真正连上以后（经服务器，或局域网上报协议 9 以上的），电脑才记住它会签名（`phones.json` 的 `signedConnect`，`host.log` 里有 `session: phone … signs its requests (protocol 9): …`），之后经服务器不带签名的请求一律拒绝，不带签名的 `bye` 只当作手机和服务器之间断了线（已连上的会话照常）。从这时起，服务器不能以这部手机的名义开会话、顶掉在用的会话或改屏幕尺寸。手机这边也按电脑记住它在局域网上会签名，之后不认它在局域网上不签名的接受、拒绝、结束、出错（同一网段的人谁都能往这条连接里写东西）。还没堵上的：记号记下之前（刚配对、重新配对后）服务器仍能剥掉签名；经服务器的接受、拒绝、结束不签名，服务器能伪造一个「没配对」（手机提示「这台电脑已经不认这台手机了，请回到首页重新配对」）骗人重新配对，而重新配对会清掉记号；服务器能把一个签了名的请求扣住、两分钟内晚些再送；电脑重启后两分钟内，截下的请求能重放一次（见过的会话号只记在内存里）；拒绝服务挡不住。
- 配对码 9 位：前 3 位给服务器用来找到电脑，后 6 位服务器见不到。手机和电脑用 SPAKE2 互相证明知道完整的码，双方的 ID 和公钥都在被确认的内容里；一个码最多试 5 次。
- 画面和输入走 WebRTC（DTLS-SRTP），直连或经 TURN 中转，服务器都看不到内容。服务器只在有电脑白名单（或以 `-open` 启动）时才发 TURN 凭据；手机的凭据只在电脑接受了的会话里发放，12 小时后过期，服务器忘掉这个会话（结束、一方离开 15 分钟、最长 24 小时）就提前失效。
- 客户端只认服务器证书的指纹（不依赖 CA），没有指纹就不连。App 的更新清单要有发布密钥的签名，内核和 APK 按清单里写的大小和 SHA-256 下载、校验：比写的大就停下（APK 提示「下载失败：文件比应有的大」，内核在后台下载，不提示；清单没写大小时，内核最多 32 MiB、APK 最多 256 MiB），对不上就不用。新内核先试用（到手机连上电脑、或在首页停留 3 秒为止）：试用中 Java 层崩溃一次（未捕获的异常，或内核建不起界面），App 下次启动（进程重新起来）时退回上一个版本。未捕获的异常会结束进程，再打开就退回了；内核建不起界面时 App 只显示「掌控启动失败，请重新打开；如果一直这样，请重新安装。」，进程并不退出，这时直接再打开用的仍是这个内核，要先让进程结束（比如从最近任务里划掉 App，或在系统设置里强行停止它）再打开。原生代码崩溃、被系统杀掉这类外壳看不到的，两次启动都没试用完，第三次启动时退回。试用失败的那个之后不再下载、安装。
- 电脑端的本地控制接口只听回环地址，要一个只有管理员读得到的令牌。
- 数据文件夹 `C:\ProgramData\palmdesk` 的所有者是 Administrators 组，只有 SYSTEM 和管理员能进。任何用户都能在 `C:\ProgramData` 下建文件夹，所以电脑端每次启动都检查它和里面的每一项：属于别的账户、给了别人权限，或者是指向别处的链接，就拒绝启动（抢先建好文件夹的人放进去的手机名单、配置不能信）。`config.json` 坏了就改用上一份好的 `config.json.bak`；`phones.json` 坏了不当成「没有手机」，在修好之前不信任任何手机，也不开配对码。
- 电脑端以管理员身份运行。在开着 UAC 的管理员账户上，从手机打开的程序请资源管理器去开，以普通权限运行，和在桌面上双击一样（等了 3 秒还没交到资源管理器手里的——比如找资源管理器时卡住了——由电脑端自己以管理员身份打开；已经交给资源管理器、只是它还没回话的，不再自己打开，免得开出第二个以管理员身份运行的）。要管理员权限的仍由电脑端直接以管理员身份打开，因为 UAC 的确认框出现在安全桌面上，手机看不到也点不了：程序清单或兼容性设置要求的、安装程序和安装包、勾了「以管理员身份运行」的快捷方式。从底栏「应用」里打开的，看「开始」菜单里这一项用的快捷方式（「开始」菜单根目录里的也算，「启动」文件夹里的不算）。快捷方式指向的程序不在了就不打开，手机提示「打开失败」。事先看不出来的——程序启动后才自己申请管理员权限——仍会在电脑上弹 UAC 确认框：交给资源管理器后 15 秒还没看到它的窗口，手机提示「没看到它的新窗口：它也许已经开着，或在电脑上等确认，或者没有窗口」（已经开着、本来就在前台的不提示；经启动器打开的程序，比如用 Squirrel 安装的，已经开着时也会提示）。没人坐在电脑前的话，可以在 `config.json` 里设 `"launchElevated": true`（重启电脑端生效），所有程序都以管理员身份打开（以前的做法）。内置 Administrator 账户、或关了 UAC 的电脑上，程序一直是直接打开的。
- 已知的弱点：首次安装的下载链接是明文 HTTP（服务器用的是自签名证书，浏览器不认）。新手机第一次安装建议直接把 APK 拷过去装，或者给服务器配一个域名和受信任的证书后自行改造。
- 电脑有公网 IPv6 时，能不能被外面直接连到取决于路由器和系统防火墙。`router-check` 可以让在外面的手机实测一次，结果写进日志和 `status`。

这是个人项目，没有经过第三方安全审计。

## 已知限制

- 电脑端只支持 Windows，手机端只有 Android。
- 一台电脑同时只服务一部手机；新的手机连上来会顶掉正在连的那部。
- 滚动、键盘的若干规则是照着具体程序的行为调的（Windows Terminal、基于 Chromium 的浏览器、Claude Code 的全屏界面），这些程序改了行为就要跟着调。
- 桌面图标的排列依赖资源管理器的内部行为（见设计文档），换 Windows 版本可能要重新测。断开时电脑锁着屏的话，图标要等解锁、显示器恢复后几秒才放回（`host.log`：`desktop icons: put back once the display is idle`）。
- 虚拟显示驱动不一定接受 120 Hz：不接受时电脑端自动只用 60 Hz，记在数据文件夹的 `no-high-rate` 里，第 1 次后隔 1 天、第 2 次后隔 7 天、再往后隔 30 天，有要高帧率的手机连上时再试；删掉这个文件，下一次要高帧率的连接就试（电脑端没在跑时删的，它下次启动时就试；见设计文档「显示」）。
- 手机和电脑的时钟差两分钟以上时，经服务器连不上（手机会提示校准时间）；局域网直连不受影响。
- 手机或电脑换回协议 9 以前的版本时：电脑换回旧版，手机在局域网上照常能连（电脑签了名的 offer 就算接受），连上以后电脑在会话里报出旧版本，手机就不再要求它在局域网上签名。电脑记下这部手机会签名以后，手机再用协议 9 以前的内核（比如把旧代码当新版本发布：手机只装比正在用的新的内核），经服务器会被拒（`signature-required`），局域网照常；要再经服务器连，得让内核更新回协议 9 以上，或者重新配对。新内核试用时崩溃、被退回旧版的不算：那时电脑还没记（它要等签了名的会话真正连上才记，手机连上时、或在首页停留 3 秒后就结束试用，之后不再退回）。
- 走服务器中转（TCP）时，发送跟不上就切掉旧画面、降码率，判断用的阈值是估的，没在各种真实链路上量过。
- 共用剪贴板按复制时间判断哪份更新，几种很窄的时机仍会判错：两边的复制只差不到网络单程的时间时，两边最后可能不是同一份；在电脑上刚复制、电脑端还没看到（它每 0.4 秒看一次）时手机较旧的一份到了，仍会盖过它（见设计文档「剪贴板和文件」）。

## 第三方

- [pion/webrtc](https://github.com/pion/webrtc) 等 pion 组件（MIT）、[coder/websocket](https://github.com/coder/websocket)（ISC）、`golang.org/x/sys`（BSD-3-Clause）。
- 手机端：`io.github.webrtc-sdk:android`（WebRTC，BSD 风格协议）、OkHttp（Apache-2.0）。
- [Virtual Display Driver](https://github.com/VirtualDrivers/Virtual-Display-Driver)（MIT）：虚拟显示器驱动，单独下载。
- FFmpeg：单独安装，运行时调用。
- 双指手势的判定参照了 Chromium 远程桌面客户端的做法；在模拟器上注入多点触摸的办法和 scrcpy 相同。

`Required Notice: Copyright (c) 2026 the palmdesk authors`
