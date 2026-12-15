# wintomac

**在 Windows / Linux / macOS 上直接构建 macOS `.app` 与 `.dmg` 安装包——零 macOS 依赖。**

`wintomac` 是一个纯 Go 的单文件工具，把发版流程里所有"必须有一台 Mac"的环节全部搬进了代码：

| 原本需要 Mac 的步骤 | wintomac 的替代实现 |
|---|---|
| `codesign` | 纯 Go 实现的 ad-hoc 签名：SuperBlob（`0xfade0cc0`）+ CodeDirectory v0x20400（SHA-256 页哈希）+ `LC_CODE_SIGNATURE` 注入。Apple Silicon 内核会直接 SIGKILL 未签名二进制，这一步不可省。 |
| `iconutil` | 纯 Go 写 `.icns`，PNG 数据原样嵌入（`icp4`…`ic14`）——**alpha 通道逐字节保留**，正是第三方转换器弄丢透明度（黑底图标）的根因。 |
| `hdiutil create` | 完整的 **HFS+ 卷写入器**（卷头、分配位图、catalog B-tree、extents/attributes B-tree），再封装成 **UDIF（DMG）**：zlib（`UDZO`）压缩 run、双 CRC32 校验、符合规范的 koly trailer。 |
| Finder 拖拽美化 | 可选 `/Applications` 符号链接（拖拽安装）、DMG 根目录附带额外文件（README、LICENSE…）。 |

不需要 Xcode、不需要 macOS 虚拟机、不需要 SSH 跳板机。交叉编译你的 Go 程序，一条命令出 DMG。

## 安装

```sh
go install github.com/samaidev/wintomac/cmd/wintomac@latest
```

或从 [Releases](https://github.com/samaidev/wintomac/releases) 下载预编译二进制（`windows/amd64`、`linux/amd64+arm64`、`darwin/amd64+arm64`）。

## 用法

```sh
# 1. 交叉编译
GOOS=darwin GOARCH=arm64 go build -o mytool-darwin-arm64 ./cmd/mytool

# 2. 打包（在 Windows / Linux / macOS 上都可以）
wintomac \
  -exe mytool-darwin-arm64 \
  -id com.example.mytool \
  -name MyTool \
  -version 1.2.0 \
  -icon icon.png \
  -extra README.md,LICENSE \
  -appslink \
  -out dist
```

产出 `dist/MyTool.dmg`：

```
MyTool.dmg  (UDZO 压缩, 大小自动)
├── MyTool.app/            (已签名, Info.plist + MacOS/MyTool + Resources/MyTool.icns)
├── README.md              (-extra)
├── LICENSE                (-extra)
└── Applications → /Applications   (-appslink, 拖拽安装)
```

### 参数

| 参数 | 默认 | 说明 |
|---|---|---|
| `-exe` | *(必填)* | darwin Mach-O 可执行文件（`GOOS=darwin` 的构建产物） |
| `-id` | *(必填)* | bundle identifier，如 `com.example.mytool` |
| `-name` | 取自 exe 文件名 | 应用 / bundle / 可执行文件名 |
| `-version` | `1.0.0` | CFBundleVersion 与 ShortVersionString |
| `-icon` | *(无)* | 主 PNG（≥16 px）；大于主图尺寸的档位自动跳过，alpha 保留 |
| `-volume` | 应用名 | DMG 卷名 |
| `-volsize` | 自动 | 卷大小（MB） |
| `-minsys` | `11.0` | LSMinimumSystemVersion |
| `-lsuiElement` | 关 | 菜单栏 / 托盘类应用：不占 Dock、不出现在 ⌘Tab |
| `-extra` | *(无)* | 逗号分隔的文件/目录，复制到 DMG 根目录 |
| `-appslink` | 关 | 添加 `/Applications` 符号链接 |
| `-appout` | *(无)* | 额外输出 .app 的 zip |
| `-out` | `.` | DMG 输出目录 |

### 裸二进制签名（`wintomac sign`）

交叉编译出来的 Mach-O 不带任何签名。这在 Apple Silicon 上是致命的：内核会直接
终止未签名的 arm64 二进制（Intel 机器宽松一些，但 Gatekeeper 不会）。`wintomac
sign` 写入 ad-hoc 签名，用的是 `.app` 打包链路同一套 CodeDirectory 写入器，
`Info.plist` / `CodeResources` 特殊槽留空，等价于对单个文件执行 `codesign -s -`：

```sh
wintomac cross -repo ./myapp -out dist/mytool-arm64 -arch arm64
wintomac sign -in dist/mytool-arm64 -id com.example.mytool -v
# 在 macOS 上验证：
codesign --verify --strict dist/mytool-arm64   # 退出码 0
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `-in` | *(必填)* | 待签名的 Mach-O（thin 或 universal） |
| `-id` | *(必填)* | 签名标识，如 `com.example.mytool` |
| `-out` | 同 `-in` | 另存路径（默认原地覆盖） |
| `-v` | 关 | 打印签名前后体积变化 |

全程不涉及 Developer ID：签名是 ad-hoc（`flags=0x2`），所以二进制能从终端、
脚本、一行安装命令直接跑，但 `spctl --assess` 仍会拒绝，双击 `.dmg` 仍被
Gatekeeper 的公证检查拦住。签名要放在 `wintomac cross` 之后、打包之前，或者
直接把签好的文件喂给 `-exe`。

## 作为库使用

每个环节都是独立包，可以嵌入你自己的构建系统：

```go
import (
    "github.com/samaidev/wintomac/appbundle"
    "github.com/samaidev/wintomac/codesign"
    "github.com/samaidev/wintomac/dmg"
    "github.com/samaidev/wintomac/hfs"
    "github.com/samaidev/wintomac/icns"
)

signed, _ := codesign.Sign(exeBytes, "com.example.mytool")   // ad-hoc 签名
icon, _ := icns.BuildFromPNG(pngBytes)                        // 保 alpha 的 .icns
tree, _ := appbundle.Build(appbundle.Spec{Name: "MyTool", Identifier: "com.example.mytool",
    Version: "1.0.0", ExecutableBytes: signed, IconICNS: icon})
root := appbundle.Dir("MyTool", *tree, appbundle.Symlink("Applications", "/Applications"))
img, _ := hfs.Build("MyTool", &root, 32*1024*1024)            // HFS+ 卷
dmgBytes, _ := dmg.Wrap(img, dmg.Options{VolumeName: "MyTool"}) // UDIF DMG
```

包一览：`codesign`（Mach-O ad-hoc 签名）、`icns`（图标容器）、`appbundle`（bundle 组装 + 内存文件树）、`hfs`（HFS+ 卷写入）、`dmg`（UDIF 封装）、`plist`（XML + 二进制 plist 编码，零依赖）、`macho`（Mach-O 解析）。

## 磁盘布局

DMG 完全复刻现代 `hdiutil` 的产物（已在 macOS 15 上逐字段比对）：HFS+ 卷被包裹在 **GPT 分区表**中——保护性 MBR、主 GPT、Apple_HFS 分区、备份 GPT——blkx 表含 8 个条目。diskimages 会以错误 -192 拒绝裸单条目 blkx，因此 GPT 结构是必需的，不是装饰。

## 正确性验证

`go test ./...` 会在测试中现场交叉编译一个真实 darwin 二进制，跑完整个流水线，然后**独立于写入器**重新解析产物（`internal/verify`）：

- koly trailer：全部字段按规范偏移核对（dataForkLength@32、xmlOffset@216、imageVariant@488、sectorCount@**492**）；资源叉指针为零（Apple 现代风格）
- 每个 blkx 条目的 zlib/raw run 解压、逐条目 CRC32 重算，并按扇区**完整重建整个 GPT 磁盘**
- GPT：保护性 MBR 签名、主/备 GPT 头
- catalog B-tree：记录长度（文件记录 248 字节、目录记录 88 字节）、偏移数组降序存放、thread 记录类型（3=目录 / 4=文件）、unix mode 位（`0100755`/`040755`/`0120777`）、fork 结构位于 112/192/272/352
- 通过 extent 描述符重建文件内容并与输入比对
- 签名：SuperBlob/CodeDirectory 结构、identifier、对最终镜像逐页重算 SHA-256

真机冒烟测试（格式逐字段逆向自 macOS 15 的 `hdiutil` 产物）：产出的 DMG 可 `hdiutil attach` 挂载、`fsck_hfs` 可遍历、`codesign -dvvv` 可解析 ad-hoc 签名（CodeDirectory v0x20400、SHA-256）、签名后的二进制**可直接从挂载卷运行**。

另有独立 Python 校验器 `tools/verify_dmg.py`，可用于校验任何 wintomac 产出的 DMG：

```sh
python3 tools/verify_dmg.py dist/MyTool.dmg MyTool
```

## 已知限制（v0.1）

- catalog B-tree 为完整多叶子 B-tree（含 index 节点与尾随孩子指针，符合 TN1150）：单个 DMG 可容纳 **数千文件**。每个文件一个连续 extent（单描述符）；暂无 extents 溢出 spill。
- 不支持 APFS；压缩仅 zlib；无资源叉。
- 只读挂载时 `fsck_hfs` 可能提示一条"volume header needs minor repair"的轻微修复项；不影响挂载与读写。
- `-background` 为 DMG 提供美化：`.DS_Store`（窗口边界、图标视图参数、背景图别名）+ `-iconpos` 图标坐标。背景格式逆向自 Apple 并通过本地独立校验；真机 Finder 视觉确认待完成。

## 参考

- [Apple TN1150 — HFS Plus Volume Format](https://developer.apple.com/library/archive/technotes/tn/tn1150.html)
- [libdmg-hfsplus](https://github.com/opensource-apple/libdmg-hfsplus)（UDIF/mish 布局参考）
- Apple `hfs_format.h` 与 Linux `fs/hfsplus` 磁盘结构定义

## 许可

[MIT](LICENSE)
