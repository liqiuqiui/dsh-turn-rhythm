# Turn Rhythm

让 DSH 对话区左缘的「轮次导航」刻度随电脑正在播放的音乐律动。

![icon](plugin/icon.svg)

## 结构

```
plugin/                 DSH bundle（宿主插件 + Web 客户端）
  index.js              宿主：拉起采集进程、解析 JSONL、SSE 推送
  client.js             客户端：驱动 DSH 自带的轮次导航刻度（原竖条）
  cordis.patch.yml      插件行声明
  locale/{en,zh}.json   显示标题与描述
  docs/DETAIL.md        插件详情页
native-macos/           macOS 采集助手（Swift + Core Audio Process Tap）
native-windows/         Windows 采集助手（Go + WASAPI loopback）
probe/                  调研阶段的验证程序，非交付物
```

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
| 包络 | 上升 0.55 / 下降 0.12 |
| 峰值保持 | 26 帧后按 0.88 衰减 |
| 输出帧率 | 30fps |

## 构建与安装

macOS 助手：

```sh
cd native-macos
CLANG_MODULE_CACHE_PATH=$PWD/.mc SWIFT_MODULE_CACHE_PATH=$PWD/.mc \
  swiftc -O src/main.swift -o bin/turn-rhythm-tap
```

Windows 助手：

```sh
cd native-windows && ./build.sh
```

安装插件（DSH 内）：**插件 → 添加插件 → 选择本地目录** `plugin/`。

## 验证状态

| 项 | 状态 |
|---|---|
| macOS 采集真实系统音频 | ✅ 已实测（440Hz 精确落在第 12 频段，峰值 0.77） |
| 宿主 SSE 推送 | ✅ 已实测（73 帧/3 秒，元数据事件正常） |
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

长度映射：静默时还原 DSH 原样 0.6；播放时 `0.45 → 1.25`（9px→25px），drive = min(1, pulse×1.15 + 归一化电平×0.15)。CSS 过渡 30ms。

参考：
- audioMotion-analyzer — https://github.com/hvianna/audioMotion-analyzer
- librosa onset_strength — https://librosa.org/doc/latest/generated/librosa.onset.onset_strength.html
- Web Audio AnalyserNode.smoothingTimeConstant — https://developer.mozilla.org/en-US/docs/Web/API/AnalyserNode/smoothingTimeConstant
