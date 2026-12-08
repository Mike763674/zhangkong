# Virtual Display Driver（只放驱动文件）

电脑端用 [Virtual Display Driver](https://github.com/VirtualDrivers/Virtual-Display-Driver)（MIT 协议，SignPath Foundation 签名）生成手机尺寸的虚拟显示器。驱动文件不在本仓库里：

1. 从上游的发布页下载 `VirtualDisplayDriver-x64.Driver.Only.zip`（开发时用的是 26.12.3：<https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/tag/26.12.3>）。
2. 把里面的 `MttVDD.dll`、`MttVDD.inf`、`MttVDD.cat` 解压到这个文件夹。
3. 管理员运行 `palmdesk-host install-driver third_party\vdd`。

驱动的配置在 `C:\VirtualDisplayDriver\vdd_settings.xml`，电脑端在每次会话前改写它（要哪些分辨率、刷新率），不用手动编辑。
