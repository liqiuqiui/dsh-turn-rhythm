# Windows 音频采集助手（WASAPI loopback）

用 WASAPI loopback 采集**默认播放设备**（扬声器/耳机）的输出，做 2048 点 FFT 后按 30fps
输出 32 个对数频段，协议与 macOS 端（`native-macos/src/main.swift`）完全一致。

> ⚠️ **运行时行为未在 Windows 实机上验证。** 开发机为 macOS，只能完成交叉编译、
> `go vet` 和在 macOS 上跑 DSP 单元测试。首次在 Windows 上使用请按下面的
> [验证步骤](#在-windows-上验证) 逐项确认。

## 文件

| 文件 | 作用 |
|---|---|
| `src/main.go` | `//go:build windows`：COM vtable 直调、WASAPI 初始化与采集循环、信号处理、`main` |
| `src/dsp.go` | 平台无关：协议结构、Hann 窗 + FFT + 频段、envelope、`WAVEFORMATEX` 解析、采样解码 |
| `src/dsp_test.go` | 平台无关的 DSP 测试（黄金值来自 macOS 端实测，可在任意主机跑） |
| `src/other.go` | `//go:build !windows` 的占位 `main`，让非 Windows 上 `go vet ./...` / `go test ./...` 可用 |
| `build.sh` | 构建脚本，产物 `bin/turn-rhythm-tap.exe` |
| `go.mod` | 模块 `turn-rhythm-tap`，**零第三方依赖**（仅标准库 `syscall` + `unsafe`） |

## 构建

### 在 macOS / Linux 上交叉编译

```sh
cd native-windows
./build.sh                 # → bin/turn-rhythm-tap.exe（windows/amd64）
GOARCH=arm64 ./build.sh    # → 同路径，windows/arm64
```

`build.sh` 会先跑 `go vet ./src` 再 `go build`，并设置 `CGO_ENABLED=0 GOOS=windows`。
为了在沙箱/CI 里也能构建，缓存默认放在模块内（`native-windows/.gocache`、
`.gopath`），不会写 `~/go`；想用默认缓存可以 `GOCACHE=... GOPATH=... ./build.sh`。
`GO=/path/to/go ./build.sh` 可指定 Go 可执行文件（本机是 `/opt/homebrew/bin/go`，Go 1.26.5）。

等价的裸命令：

```sh
cd native-windows
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o bin/turn-rhythm-tap.exe ./src
```

### 在 Windows 上构建

需要 Go ≥ 1.21（`go.mod` 的 `go 1.21`）。在 PowerShell 里：

```powershell
cd native-windows
$env:CGO_ENABLED = "0"; $env:GOOS = "windows"; $env:GOARCH = "amd64"
go vet ./src
go build -trimpath -ldflags="-s -w" -o bin\turn-rhythm-tap.exe ./src
```

（有 Git Bash / WSL 的话直接 `./build.sh` 也可以。）

宿主插件按 `native-windows/bin/turn-rhythm-tap.exe` 找这个二进制（见 `plugin/index.js`
的 `helperPath`）。

## 协议

stdout，每行一个 JSON 对象，行尾 `\n`，无缓冲（每帧一次 `write`）：

```
{"ready":1,"rate":48000,"channels":2,"bands":32}
{"t":<unix毫秒>,"b":[32个0..1],"p":[32个0..1],"r":<rms 0..1>,"v":<peak 0..1>,"s":<1|0>}
```

- `ready` 在 `IAudioClient::Start()` 成功之后、第一帧之前打印一次；`rate`/`channels`
  取自设备混音格式（`GetMixFormat` 的 `nSamplesPerSec` / `nChannels`）。
- 之后约 30fps 一帧：`b` 包络电平、`p` 峰值保持、`r` 平滑 RMS（×3 后 clamp 到 1）、
  `v` 平滑峰值、`s` 最近 1.2 秒内是否出过声。
- 出错：`{"e":"<错误码>","d":"<详情>"}` 然后 `exit(1)`。错误码表见下。

## 在 Windows 上验证

### 0. 跑 DSP 单测（可选，不需要声卡）

```powershell
cd native-windows
go test ./src/...
```

期望 `ok  turn-rhythm-tap/src`。这些测试把 Go 的频谱输出与 macOS 端实测的
数值逐频段比对（见“与 macOS 端的算法对齐”），所以在 Windows 上也能复现。

### 1. 直接运行采集程序

```powershell
cd native-windows
.\bin\turn-rhythm-tap.exe
```

期望：

1. 第一行是 `{"ready":1,"rate":48000,"channels":2,"bands":32}`（`rate` 可能是 44100，
   `channels` 可能是 2 或更多，取决于设备混音格式）。
2. 之后每秒约 30 行，形如
   `{"t":1730000000000,"b":[...],"p":[...],"r":0.123,"v":0.456,"s":1}`。
3. 播放音乐：`b`/`p` 有非零项、`r`/`v` > 0、`s` = 1；**暂停/静音 1.2 秒后** `s` 变 0，
   `b`/`p` 逐渐衰减到 0。
4. `Ctrl+C` 正常退出（退出码 0）。

只看前几行可以：

```powershell
.\bin\turn-rhythm-tap.exe | Select-Object -First 5
```

（`Select-Object -First` 会提前关掉管道，程序会以 `stdout_failed` 退出 1，这是预期的。）

也可以用 PowerShell 解析一帧确认字段：

```powershell
$lines = & .\bin\turn-rhythm-tap.exe | Select-Object -First 3
$lines[0]
$f = $lines[1] | ConvertFrom-Json
"bands=$($f.b.Count) peaks=$($f.p.Count) r=$($f.r) v=$($f.v) s=$($f.s) t=$($f.t)"
```

期望 `bands=32 peaks=32`，`r`/`v`/`s` 在 0..1 之间。

### 2. 静音与空闲行为

- 停止播放 → 1.2 秒后 `s` 应为 0；再等几秒 `b`、`p`、`r`、`v` 应回落到 0（约 1~2 秒内）。
- 不播放任何声音直接启动 → `ready` 之后仍应持续出帧（全 0），不能卡死或刷屏。

### 3. 通过 DSH 插件验证（端到端）

1. 安装并启用 `plugin/`，打开 DSH 页面。
2. 查看状态接口（端口以当前 DSH 的 `window.location.port` 为准）：

   ```powershell
   curl http://127.0.0.1:<port>/turn-rhythm/status
   ```

   期望包含 `"platform":"win32"`、`"ready":true`、`"running":true`，`info` 里有
   `sampleRate`/`channels`/`bands`。`error` 应为 `null`。
3. 打开 `http://127.0.0.1:<port>/turn-rhythm/stream` 应看到 `event: meta` 和连续的
   `data: {...}` 帧；左侧历史列表的竖条应随音乐律动。
4. 如果 `status` 里的 `error` 非空：按错误码排查（见下）。

### 4. 设备切换

播放中把默认输出设备切到另一个（比如扬声器 → 蓝牙耳机）：

- 助手会以 `device_invalidated` 退出(1)；
- 宿主插件（`plugin/index.js` 的 `scheduleRestart`，3 秒后重启）会重新拉起助手，
  新进程读取新的默认设备并再次输出 `ready`。
- 若新设备的采样率变了，`ready` 行里的 `rate` 也会跟着变。

### 5. 16-bit PCM 路径

共享模式混音格式通常就是 32-bit float，16-bit 是少数驱动的情况。想验证可把设备默认格式
改成 16 位（设置 → 系统 → 声音 → 该输出设备 → 格式 → “16 位，44100 Hz”），再运行：

- `ready` 行的 `rate` 应为 `44100`；
- 帧的数值应与 32-bit float 时基本一致（同一条 `decodeMono` 路径，按 `blockAlign`
  取第 0 声道，`int16/32768`）。

## 实现要点

### 调用链与 vtable 下标

WASAPI 接口继承自 `IUnknown` 而**不是 `IDispatch`**，所以 `go-ole` 的 `oleutil.CallMethod`
无法调用它们。本实现不依赖 go-ole：`comCall(this, index, args...)` 从接口指针读出
vtable，取 `index` 处的函数指针，用 `syscall.SyscallN` 以 `this` 作为第一个参数直调。

| 接口 | vtable 下标 | 方法 |
|---|---|---|
| `IUnknown` | 2 | `Release`（`QueryInterface`=0、`AddRef`=1 未用到） |
| `IMMDeviceEnumerator` | 4 | `GetDefaultAudioEndpoint(eRender=0, eConsole=0, &device)` |
| `IMMDevice` | 3 | `Activate(&IID_IAudioClient, CLSCTX_ALL=0x17, nil, &client)` |
| `IAudioClient` | 3 / 8 / 10 / 11 / 14 | `Initialize` / `GetMixFormat` / `Start` / `Stop` / `GetService` |
| `IAudioCaptureClient` | 3 / 4 / 5 | `GetBuffer` / `ReleaseBuffer` / `GetNextPacketSize` |

流程：

1. `CoInitializeEx(nil, COINIT_MULTITHREADED=0)`（`S_FALSE` 也算成功）；
2. `CoCreateInstance(CLSID_MMDeviceEnumerator, …, IID_IMMDeviceEnumerator)`；
3. `GetDefaultAudioEndpoint(eRender, eConsole)` → `IMMDevice`；
4. `IMMDevice::Activate(IID_IAudioClient)` → `IAudioClient`；
5. `GetMixFormat()` → `WAVEFORMATEX*`（`CoTaskMemFree` 释放）；
6. `Initialize(AUDCLNT_SHAREMODE_SHARED=0, AUDCLNT_STREAMFLAGS_LOOPBACK=0x20000,
   hnsBufferDuration, 0, mixFormat, nil)` —— 先试 1 秒缓冲，`E_INVALIDARG` 时退回 0；
7. `GetService(IID_IAudioCaptureClient)`；
8. `Start()` → 打印 `ready` → 每 ~33ms 打一帧，期间用 `GetNextPacketSize` 轮询并
   `GetBuffer` / `ReleaseBuffer` 排空所有包（每轮最多 64 个包，防止驱动异常时卡死）。

### 混音格式

`GetMixFormat` 返回的 `WAVEFORMATEX` 可能是 `WAVE_FORMAT_EXTENSIBLE (0xFFFE)`，此时在偏移
24 处读 `SubFormat` GUID 判断 `KSDATAFORMAT_SUBTYPE_IEEE_FLOAT`（`00000003-…`）还是
`KSDATAFORMAT_SUBTYPE_PCM`（`00000001-…`）。

| 输入 | 解码 |
|---|---|
| 32-bit IEEE float | `Float32frombits` |
| 16-bit PCM | `int16 / 32768` |
| 24-bit PCM | 3 字节小端、符号扩展后 `/ 8388608` |
| 32-bit PCM | `int32 / 2147483648` |

其他（8-bit、float64、压缩格式）报 `unsupported_format`。`wValidBitsPerSample` 小于容器
位宽（如 24-in-32）时按容器位宽归一化（数据左对齐，结果一致），未单独处理。

**单声道化：取第 0 声道**（按 `blockAlign` 步进），不做平均——与 macOS 端的
`samples[index * stride]` 完全一致（macOS 取的就是第 0 声道）。这样两端看到的是同一条信号。

### 静音 / 空闲 / 设备变化

- `AUDCLNT_BUFFERFLAGS_SILENT (0x2)`：数据未定义，按 `frames` 个数喂 0（包络和 RMS 正常衰减），
  并且**照常 `ReleaseBuffer`**。
- 没有播放时 WASAPI loopback 不产生包（`GetNextPacketSize == 0`），而 macOS 的 tap 会持续
  送静音 IO buffer。为保持两端衰减一致，`analyser.frame()` 在超过 60ms 没收到包时按经过的
  时间补 0（上限 `fftSize` 个采样）。
- `AUDCLNT_S_BUFFER_EMPTY (0x08890001)` 是成功码（`int32(hr) >= 0`），按“无数据”处理，
  不调用 `ReleaseBuffer`。
- `AUDCLNT_E_DEVICE_INVALIDATED (0x88890004)` → `{"e":"device_invalidated"}` 后 exit(1)，
  交给宿主重启（不在插件的 `FATAL_CODES` 里，3 秒后会重新拉起）。
- 空闲时 4ms 轮询一次（不用事件回调：loopback 不支持 `AUDCLNT_STREAMFLAGS_EVENTCALLBACK`）。

### 线程与 COM 生命周期

- `main` 里 `runtime.LockOSThread()`，`CoInitializeEx` 与**所有** COM 调用都在同一个
  goroutine 里（采集循环 + 30fps 出帧在同一条循环里用 `select` 驱动 ticker），
  避免 Go 把 goroutine 迁到未初始化 COM 的线程上。
- 退出路径（`run()` 的 `defer`）：`signal.Stop` → `loopback.close()`：
  `Stop` → `Release(captureClient)` → `Release(audioClient)` → `Release(device)` →
  `Release(enumerator)` → `CoUninitialize()`。错误路径先 `l.close()` 再返回，`main`
  打印 `{"e","d"}` 后 `os.Exit(1)`；正常 `Ctrl+C` / `SIGTERM` 返回 0。
- `GetMixFormat` 的内存用 `CoTaskMemFree` 释放（`Initialize` 之后）。
- `runtime.LockOSThread()` 之后不再解锁：进程生命周期就是主线程生命周期。

### 错误码

| `e` | 含义 | 插件是否会自动重启 |
|---|---|---|
| `com_init_failed` | `CoInitializeEx` 失败 | 是 |
| `enumerator_failed` | `CoCreateInstance(MMDeviceEnumerator)` 失败 | 是 |
| `no_default_device` | 没有默认渲染设备 | 否（`FATAL_CODES`） |
| `audioclient_failed` | `IMMDevice::Activate(IAudioClient)` 失败 | 是 |
| `mix_format_failed` | `GetMixFormat` 失败 | 是 |
| `unsupported_format` | 混音格式不支持（详见 `d`） | 是 |
| `initialize_failed` | `IAudioClient::Initialize(loopback)` 失败 | 否（`FATAL_CODES`） |
| `capture_client_failed` | `GetService(IAudioCaptureClient)` 失败 | 是 |
| `start_failed` | `IAudioClient::Start` 失败 | 是 |
| `device_invalidated` | 默认设备变化/被移除 | 是（3 秒后） |
| `capture_failed` | 运行中 `GetNextPacketSize`/`GetBuffer` 其他失败 | 是 |
| `stdout_failed` | 写 stdout 失败（宿主关闭了管道） | —（不再打印） |
| `unsupported_platform` | 非 Windows 构建的占位 main | 否（`FATAL_CODES`） |

`d` 里带 HRESULT，例如 `initialize_failed` 的 `d` 会是
`IAudioClient::Initialize(loopback): hr=0x88890008 (AUDCLNT_E_UNSUPPORTED_FORMAT)`。

## 与 macOS 端的算法对齐（已校准）

这一节是**实测**结果，不是估计：在 macOS 上用 Swift 直接调用
`vDSP_hann_window` / `vDSP_DFT_zrop` 跑出参考值，再用同一组信号跑 Go 的 `spectrum`。

| 项 | macOS（Swift / Accelerate） | Windows（Go） |
|---|---|---|
| 窗函数 | `vDSP_hann_window(..., vDSP_HANN_NORM)` = `sqrt(8/3) * 0.5*(1-cos(2πi/N))`，N=2048 | 同式（`hannNormGain`） |
| 窗求和 | 1672.1854 | 1672.1850（float64 求和误差） |
| 频段 | 32 段，40Hz–16kHz 对数；`low=clamp(floor(lo/binW),1,1023)`，`high=max(low+1,min(1024,ceil(hi/binW)))` | 逐段一致（`TestBandRangesMatchMacOS` 逐字比对） |
| 幅度归一化 | vDSP 实 DFT 输出是教科书 DFT 的 2 倍，再乘 `2/N` | 教科书 DFT，乘 `4/N` |
| 频段 RMS | `sqrt(Σ(v²)/bins)`，`min(1,max(0,pow(rms*7.5,0.58)))` | 同 |
| 包络 | 上升 0.55 / 下降 0.12，峰值保持 26 帧后 ×0.88 | 同 |
| 平滑 | `rms += (rms-s)*0.25`，`peak += (peak-s)*0.35`，`rms>0.003` 记为出声，`s` 窗口 1.2s | 同 |
| 单声道 | 第 0 声道 | 第 0 声道 |

校准黄金值（48kHz，窗内 2048 点正弦）：1kHz 满幅 → 第 17 段 `1.0000`、第 16 段 `0.5967`；
100Hz 满幅 → 第 0 段 `0.4261`、第 3~6 段 `1.0000`；8kHz 满幅 → 第 28 段 `1.0000`；
直流 0.5 → 第 0 段 `1.0000`。`dsp_test.go` 里对这 5 组 32 个频段值做 `±5e-4` 比对，
还固定了窗求和、窗峰值、频段区间和 envelope 的三个系数。

> 注：Swift 端用 `Float`（float32），Go 端用 `float64`；逐段差异在 1e-4 量级，肉眼不可见。
> 若把骨架里原来的 `(fftSize-1)` 分母窗 + `2/N` 缩放直接照搬，Windows 的频段 RMS 只有
> macOS 的约 0.61 倍（`pow(…, 0.58)` 之后约 0.75 倍），所以这里按实测校准过。

## 已知限制

- **运行时未在 Windows 实机验证**（唯一未闭环项）：编译、vet、DSP 数值对齐都已在本机完成；
  WASAPI 调用本身只做了代码审查。
- 只采集**默认渲染设备**（`eRender` + `eConsole`）。设备切换/拔出 → `device_invalidated`
  退出，依赖宿主重启（插件会 3 秒后重启）。不会在同进程内热切换设备。
- 只支持**共享模式** loopback。独占模式（ASIO / WASAPI exclusive）的流不经过系统混音器，
  采不到；受 DRM 保护的音频同样可能静音。
- 采样率以启动时 `GetMixFormat` 为准；运行中设备格式变化需重启助手。
- 不支持 8-bit PCM、float64、压缩格式；`WAVEFORMATEXTENSIBLE` 的
  `wValidBitsPerSample < 容器位宽` 未单独换算（按容器位宽归一化）。
- 静音包按 `AUDCLNT_BUFFERFLAGS_SILENT` 处理；`DATA_DISCONTINUITY` / `TIMESTAMP_ERROR`
  被忽略（不重置窗口）。
- 空闲补零阈值 60ms、补零步长按 `frame()` 的时间差，是 macOS 静音 IO buffer 的近似
  （macOS 的平滑是按 IO 回调次数推进的，两端在静音边界的衰减速度可能有几十毫秒的差）。
- 事件回调未使用（loopback 不支持），空闲时 4ms 轮询一次，有极少量 CPU 占用。
- 只在 amd64 上交叉编译并 `go vet` 过；arm64 也构建通过但同样未实机验证。
- 16-bit PCM 路径只用合成数据单测过（`TestDecodeInt16`），未在真实 16-bit 混音格式设备上跑过。
