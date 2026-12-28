# Turn Rhythm

让 DSH 对话区左缘的「轮次导航」刻度随电脑正在播放的音乐律动。

![icon](plugin/icon.svg)

## 结构

```
plugin/                 DSH bundle（宿主插件 + Web 客户端）
  index.js              宿主：拉起采集进程、解析 JSONL、SSE 推送
  client.js             客户端：驱动 DSH 自带的轮次导航刻度（原竖条）
  bin/                  随包预编译的原生采集程序（安装时无需编译）
    darwin/             macOS 通用版（arm64 + x86_64，已 ad-hoc 签名）
    win32/              Windows x64（MSVC）
  cordis.patch.yml      插件行声明
  locale/{en,zh}.json   显示标题与描述
  docs/DETAIL.md        插件详情页
native-rust/            统一采集器源码（Rust + flexaudio + 共用 FFT/频段/包络）
scripts/build-native.sh 一键编译双平台并写入 plugin/bin/
```

采集器使用 `flexaudio` 的 `SystemLoopback`：macOS 底层是 Core Audio Process Tap，Windows 底层是 WASAPI loopback。FFT、频段划分与包络在同一套 Rust 代码里，两端不会跑偏。

## 数据流

```
系统音频 ──► 原生助手（FFT → 32 频段）──► JSONL ──► 宿主插件
                                                      │ SSE
                                                      ▼
                               客户端：把频谱写到 DSH 轮次导航刻度的 CSS 变量上
```

采集与 FFT 都在原生进程里完成，宿主只做转发，页面侧不做音频处理，因此不需要麦克风或屏幕共享权限。

## 两端一致性

两端用相同的参数，所以视觉表现一致：

| 参数 | 值 |
|---|---|
| FFT 点数 | 2048 |
| 频段数 | 32，对数分布 40Hz–16kHz |
| 窗函数 | Hann |
| 频段归一化 | `min(1, max(0, (rms*7.5)^0.58))` |
| 频段平滑 | 采集端**不**做慢包络（直接输出 42ms 窗口原始能量，保留音节起音与间隙）；视觉平滑放在客户端 |
| 输出帧率 | 30fps |

## 构建与安装

预编译二进制已随包放在 `plugin/bin/` 下，**普通用户安装插件时不需要编译**。

作者更新采集代码后，在 Mac 上重新生成双平台二进制：

```sh
# 依赖：rustup + cargo；交叉编译 Windows 用 cargo-xwin
#   rustup target add x86_64-pc-windows-msvc && cargo install cargo-xwin
./scripts/build-native.sh
```

该脚本会：编 macOS arm64 + x86_64 并用 `lipo` 合成通用二进制后 ad-hoc 重签名；用 `cargo xwin` 编出 Windows x64 `.exe`。产物直接写入 `plugin/bin/`。`package.json` 的 `files` 已包含 `bin`，`npm pack` / `npm publish` 会一并带上（约 2.7MB 压缩包）。

安装插件（DSH 内）：**插件 → 添加插件 → 选择本地目录** `plugin/`，或发布到 npm 后填包名安装。

## 验证状态

| 项 | 状态 |
|---|---|
| macOS 统一 Rust 采集真实系统音频 | ✅ 已实测（DSH 内 `engine: rust`，静默 s=0 / 播放 440Hz 峰值 0.77） |
| 宿主 SSE 推送 | ✅ 已实测（30fps，前端 client 已连上 `streams:1`） |
| 客户端驱动原刻度 | ✅ 已实测（截图像素：静默 14px → 播放 22px → 停止回落 14px） |
| Windows 运行时 | ⚠️ 未验证（开发机为 macOS）；交叉编译与 DSP 单测已通过 |

## 已知限制

- macOS 首次运行需在「系统设置 → 隐私与安全性 → 屏幕与系统音频录制」中授权，否则助手会报 `tap_create_failed` 且不再重试。
- 原刻度通过 DOM 约定定位（`nav` 里的 `button[data-index]`，即 DSH 轮次导航的每轮刻度）；DSH 若改结构需同步调整。
- 仅支持 macOS 与 Windows；其他平台报 `unsupported_platform`。

## 律动算法

参考了几种常见的开源做法（均在客户端做，两端共用同一套帧）：

- **Spectral flux onset**（librosa `onset_strength` / aubio 的 onset 检测）：每个刻度只对自己那段频段的 `Σ max(0, b[i]-prev[i])` 算 flux，各自维护自适应基线（快升慢降的均值 × 1.2）与各自的 pulse（每帧 ×0.88）。所以刻度不会齐刷刷地一起跳，而是像均衡器一样错开。
- **每刻度自动增益（AGC）**：每个刻度按自己近期的峰值归一化（衰减系数 0.9985/帧），补偿音乐高频天然的能量倾斜（类似 audioMotion-analyzer 的 sensitivity / weightingFilter）。
- **Attack / release 包络**：上升 0.65、下降 0.28（每 60fps 帧），类似 Web Audio `AnalyserNode.smoothingTimeConstant` 的平滑思路。
- **频段聚合**：一个刻度不再只取单个频段，而是取它对应的一段频段（按 `turnIndex / total` 切 32 段）的平均，避免 3 个刻度时后面两根几乎不动。

长度映射：静默时还原 DSH 原样 0.6；播放时 `0.50 → 1.25`（10px→25px），`scale = 0.50 + 0.90×电平 + 0.35×脉冲`（上限 1.25）。电平主导保证每个音节的身体都被画出，脉冲只做起音强调；电平平滑 attack 0.40 / release 0.28（能在 60ms 音节间隙落下）。CSS 过渡 30ms。

参考：
- audioMotion-analyzer — https://github.com/hvianna/audioMotion-analyzer
- librosa onset_strength — https://librosa.org/doc/latest/generated/librosa.onset.onset_strength.html
- Web Audio AnalyserNode.smoothingTimeConstant — https://developer.mozilla.org/en-US/docs/Web/API/AnalyserNode/smoothingTimeConstant
