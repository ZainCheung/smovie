> [!IMPORTANT]
> 本项目与红果短剧及其运营方无任何关联，仅供学习交流，内容版权归原平台所有。

<div align="center">

<img src="docs/icon.png" width="128" alt="smovie" />

# smovie

**为短剧而生的原生桌面播放器**

流媒体式的浏览体验 · 无缝连播 · 官方弹幕

[![Release](https://img.shields.io/github/v/release/ZainCheung/smovie?color=e50914)](https://github.com/ZainCheung/smovie/releases/latest)
[![Platform](https://img.shields.io/badge/platform-macOS%20%7C%20Windows%20%7C%20Linux-lightgrey)](#安装)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/badge/license-GPL--3.0-blue)](LICENSE)

<img src="docs/screenshot-home.webp" alt="首页" />

<table>
  <tr>
    <td><img src="docs/screenshot-player.webp" alt="播放" /></td>
    <td><img src="docs/screenshot-details.webp" alt="详情" /></td>
  </tr>
  <tr>
    <td><img src="docs/screenshot-category.webp" alt="分类" /></td>
    <td><img src="docs/screenshot-charts.webp" alt="排行榜" /></td>
  </tr>
</table>

</div>

## 特性

- **原生界面**：不是套壳网页，界面由原生 UI 绘制，启动快、占用低
- **流媒体式浏览**：轮播大图、海报行、真人剧 / 漫剧 / AI 剧分类与题材筛选、热播榜单
- **无缝连播**：提前载入下一集，切集零黑屏；支持自动连播与续播进度
- **官方弹幕**：弹幕悬浮于画面之上，支持表情
- **系列剧**：自动找齐一部剧的所有季，一键追整个系列
- **观看记录与我的片单**：随时继续观看，收藏想看的剧
- **称手的播放器**：清晰度选择、倍速、长按 2 倍速、全屏，全套键盘快捷键
- **离线缓存**：片库与封面本地缓存，视频缓存大小可调

## 安装

从 [Releases](https://github.com/ZainCheung/smovie/releases/latest) 下载对应平台的安装包：

| 平台 | 安装包 |
| --- | --- |
| macOS（Apple 芯片 / Intel） | `.dmg`，已签名并公证 |
| Windows（x64 / ARM64） | `smovie-setup-*.exe` |
| Linux（x64 / ARM64） | `.deb` 或 `.tar.gz` |

## 快捷键

| 按键 | 操作 | 按键 | 操作 |
| --- | --- | --- | --- |
| `Space` | 播放 / 暂停（长按 2 倍速） | `F` | 全屏 |
| `←` `→` | 后退 / 快进 5 秒（长按 `→` 2 倍速） | `D` | 弹幕开关 |
| `Shift` + `←` `→` | 上一集 / 下一集 | `M` | 静音 |
| `↑` `↓` | 音量 | `[` `]` / `\` | 减速 / 加速 / 恢复 1x |

## 自建远程签名服务（可选）

smovie 默认使用内置纯 Go 签名，日常使用无需任何额外配置。当上游接口或签名算法调整导致内置签名暂时失效时，可以自建兼容 [openhongguo-signer](https://github.com/beilunyang/openhongguo/tree/main/signer) 的远程签名服务作为应急方案。

### 1. 部署签名服务

官方镜像发布在 Docker Hub（支持 `amd64` / `arm64`），本机运行一条命令即可启动：

```bash
docker run -d --name openhongguo-signer \
  -p 127.0.0.1:19830:19830 \
  beilunyang/openhongguo-signer:latest
```

启动约需 10～20 秒，通过健康检查确认就绪：

```bash
curl -s http://127.0.0.1:19830/ready
# 返回 {"service":"openhongguo-signer","ready":true} 即表示可用
```

> [!TIP]
> 如需部署在远程服务器上供公网访问，请务必通过 Caddy / Nginx 等反向代理开启 **HTTPS**，并设置环境变量 `-e SIGNER_TOKEN=<随机令牌>` 开启鉴权（例如用 `openssl rand -hex 32` 生成）。

### 2. 在 smovie 中启用

1. 打开 **设置 → 取源与协议 → 远程签名服务（可选）**
2. 填写 **签名服务地址**（本机示例：`http://127.0.0.1:19830`；远程示例：`https://signer.example.com`）
3. 如服务端设置了 `SIGNER_TOKEN`，在右侧填入对应 **Token**
4. 点击 **应用** 即刻生效；需要切回内置签名时，将地址留空并点击 **应用** 即可

> [!NOTE]
> - 除本机地址（`localhost`、`127.0.0.1`、`::1`）外，远程签名地址强制要求使用 `https://`。
> - 启用远程签名后，如签名服务不可达会直接报错而不会静默回退；不需要时清空地址即可恢复内置签名。

### 3. 接口协议（自行实现参考）

如需自行封装兼容服务，实现以下接口即可：

- **端点**：`POST <SignerURL>/feature-hash`
- **请求头**：`Content-Type: application/json`，配置 Token 时附带 `X-Signer-Token: <token>`
- **请求体**：
  ```json
  {
    "url": "https://api5-normal-lq.fqnovel.com/...",
    "body_hex": "可选，实际发送请求体字节的十六进制编码（GET 请求省略）"
  }
  ```
- **响应体**（HTTP 200）：
  ```json
  {
    "headers": {
      "X-Medusa": "...",
      "X-Gorgon": "...",
      "X-Helios": "...",
      "X-Khronos": "...",
      "X-Argus": "...",
      "X-Ladon": "..."
    }
  }
  ```
  smovie 会用返回结果中的上述 6 个签名头（键名不区分大小写，其中 `x-medusa` 为必填）替换请求的签名头。

## 从源码构建

需要 [Go](https://go.dev) 1.27+ 和 [Bun](https://bun.sh)。

```bash
bun install
bun run dev     # 开发模式
bun run build   # 打包到 build/
```

基于 [MyGo](https://github.com/egoist/mygo) 构建：界面全部是原生 UI，只有视频画面在 WebView 中播放。

## 许可证

[GPL-3.0](LICENSE)
