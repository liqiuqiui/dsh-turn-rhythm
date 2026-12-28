# native-rust — 统一 macOS / Windows 采集器

一份 Rust 代码同时支持 macOS（Core Audio Process Tap）和 Windows（WASAPI loopback），通过 [`flexaudio`](https://crates.io/crates/flexaudio) 的 `SourceKind::SystemLoopback` 自动选择系统后端，上层只维护一套 FFT、32 频段和包络逻辑。

## 构建

在仓库根目录执行 `./scripts/build-native.sh`（或直接运行 `./build.sh`），会编译：
- `plugin/bin/darwin/turn-rhythm-tap`：macOS arm64 + x86_64 通用二进制（lipo 合并后 ad-hoc 重签名）
- `plugin/bin/win32/turn-rhythm-tap.exe`：Windows x64 MSVC

单测：`cargo test`。依赖安装：`rustup target add x86_64-apple-darwin x86_64-pc-windows-msvc`、`cargo install cargo-xwin`。

## 与现有 Swift / Go 助手的关系

- **协议完全一致**：`{"ready":1,"rate":48000,"channels":2,"bands":32}` + 30fps 的 `t/b/p/r/v/s` JSONL 帧，错误为 `{"e":...,"d":...}`。
- **DSP 标定一致**：2048 点 FFT、`vDSP_HANN_NORM` 等价 Hann 窗（`sqrt(8/3)` 增益、分母 N）、40Hz–16kHz 32 对数频段、`pow(rms*7.5, 0.58)`、包络 0.55/0.12 与峰值保持，与现有 Mac 助手逐位对齐。
- **macOS 同播对比实测**：同时播放 440Hz 测试音，Rust 与 Swift 助手同时采：
  - RMS：0.182 vs 0.186
  - band12 峰值：0.752 vs 0.761
  - 20 个参数窗口高度误差 < 0.01。

## 两个重要坑（已在代码里处理）

1. **`silence_probe` 必须设为 `false`**：`flexaudio` 默认在静默 5 秒后主动向扬声器播放一声测试音来探测权限！代码里已显式关闭。
2. **`denoise` 保持默认关闭**：`flexaudio` 的降噪默认关闭，本原型不做处理，避免抹掉音乐高频。

## 已验证 / 未验证

- ✅ macOS 编译、`cargo test`（含 1kHz 黄金值 band17=1.0 / band16≈0.5967）、真机 440Hz 采集与 Swift 对比
- ✅ Windows `x86_64-pc-windows-msvc` 交叉编译、链接成功
- ⚠️ Windows 运行时行为**未在 Windows 实机上验证**（需到 Windows 上放音乐跑一下二进制确认 WASAPI loopback 输出）
- ⚠️ `flexaudio` 默认 20ms 分块输出固定 48kHz/双声道（内部做了重采样），静音间隙补零逻辑与 Mac 原助手一致。
