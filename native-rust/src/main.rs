// Turn Rhythm — unified macOS/Windows system-audio tap helper.
//
// Uses `flexaudio` (`SourceKind::SystemLoopback`), which resolves to Core Audio
// Process Tap on macOS and WASAPI loopback on Windows, then runs one shared
// FFT / band / envelope pipeline. Wire protocol matches the existing helpers:
//   {"ready":1,"rate":48000,"channels":2,"bands":32}
//   {"t":<unix-ms>,"b":[32 floats],"p":[32 floats],"r":<0..1>,"v":<0..1>,"s":<0|1>}
// Errors: {"e":"<code>","d":"<detail>"} then exit(1).

use flexaudio::{Event, OutputFormat, SourceKind, StreamConfig};
use std::io::{self, Write};
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

const BAND_COUNT: usize = 32;
const FFT_SIZE: usize = 2048;
const MIN_FREQ: f64 = 40.0;
const MAX_FREQ: f64 = 16_000.0;
const OUTPUT_RATE: u32 = 48_000;
const OUTPUT_CHANNELS: u16 = 2;
const IDLE_GAP: Duration = Duration::from_millis(60);

static STOP: AtomicBool = AtomicBool::new(false);

extern "C" fn on_signal(_sig: i32) {
    STOP.store(true, Ordering::SeqCst);
}

#[cfg(unix)]
fn install_signals() {
    unsafe {
        signal(2, on_signal as *const () as usize); // SIGINT
        signal(15, on_signal as *const () as usize); // SIGTERM
    }
    unsafe extern "C" {
        fn signal(sig: i32, handler: usize) -> usize;
    }
}

#[cfg(windows)]
fn install_signals() {
    unsafe extern "C" {
        fn signal(sig: i32, handler: usize) -> usize;
    }
    unsafe {
        signal(2, on_signal as *const () as usize); // SIGINT
        
        signal(15, on_signal as *const () as usize); // SIGTERM (15 on MSVC too)
    }
}

fn emit_raw(line: &str) {
    let mut stdout = io::stdout().lock();
    let _ = writeln!(stdout, "{line}");
    let _ = stdout.flush();
}

fn emit_error(code: &str, detail: &str) -> ! {
    let safe = detail.replace('\\', "\\\\").replace('"', "\\\"").replace('\n', " ");
    emit_raw(&format!("{{\"e\":\"{code}\",\"d\":\"{safe}\"}}"));
    std::process::exit(1);
}

fn round3(v: f64) -> f64 {
    (v * 1000.0).round() / 1000.0
}

fn now_ms() -> u128 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis())
        .unwrap_or(0)
}

// ------------------------------------------------------------------ spectrum

struct Spectrum {
    window: Vec<f64>,
    band_ranges: [(usize, usize); BAND_COUNT],
    cos_table: Vec<f64>,
    sin_table: Vec<f64>,
    bit_rev: Vec<usize>,
    real: Vec<f64>,
    imag: Vec<f64>,
}

impl Spectrum {
    fn new(sample_rate: f64) -> Self {
        let bin_count = FFT_SIZE / 2;
        // Matches vDSP_hann_window(vDSP_HANN_NORM): sqrt(8/3) gain, denominator FFT_SIZE.
        let hann_gain = (8.0_f64 / 3.0).sqrt();
        let window: Vec<f64> = (0..FFT_SIZE)
            .map(|i| hann_gain * 0.5 * (1.0 - (2.0 * std::f64::consts::PI * i as f64 / FFT_SIZE as f64).cos()))
            .collect();

        let log_min = MIN_FREQ.log10();
        let log_max = MAX_FREQ.log10();
        let bin_width = sample_rate / FFT_SIZE as f64;
        let mut band_ranges = [(0usize, 0usize); BAND_COUNT];
        for band in 0..BAND_COUNT {
            let low_edge = 10f64.powf(log_min + (log_max - log_min) * band as f64 / BAND_COUNT as f64);
            let high_edge = 10f64.powf(log_min + (log_max - log_min) * (band + 1) as f64 / BAND_COUNT as f64);
            let mut low = (low_edge / bin_width).floor() as usize;
            let mut high = (high_edge / bin_width).ceil() as usize;
            low = low.clamp(1, bin_count - 1);
            high = high.clamp(low + 1, bin_count);
            band_ranges[band] = (low, high);
        }

        let mut cos_table = Vec::with_capacity(FFT_SIZE / 2);
        let mut sin_table = Vec::with_capacity(FFT_SIZE / 2);
        for i in 0..FFT_SIZE / 2 {
            let angle = -2.0 * std::f64::consts::PI * i as f64 / FFT_SIZE as f64;
            cos_table.push(angle.cos());
            sin_table.push(angle.sin());
        }

        let bits = FFT_SIZE.trailing_zeros();
        let bit_rev: Vec<usize> = (0..FFT_SIZE)
            .map(|i: usize| {
                let x = (i as u32).reverse_bits() >> (32 - bits);
                x as usize
            })
            .collect();

        Self {
            window,
            band_ranges,
            cos_table,
            sin_table,
            bit_rev,
            real: vec![0.0; FFT_SIZE],
            imag: vec![0.0; FFT_SIZE],
        }
    }

    fn bands(&mut self, samples: &[f64]) -> [f64; BAND_COUNT] {
        let mut out = [0.0; BAND_COUNT];
        if samples.len() < FFT_SIZE {
            return out;
        }
        for i in 0..FFT_SIZE {
            let pos = self.bit_rev[i];
            self.real[i] = samples[pos] * self.window[pos];
            self.imag[i] = 0.0;
        }

        let mut size = 2;
        while size <= FFT_SIZE {
            let half = size / 2;
            let step = FFT_SIZE / size;
            for start in (0..FFT_SIZE).step_by(size) {
                for k in 0..half {
                    let angle_index = k * step;
                    let wr = self.cos_table[angle_index];
                    let wi = self.sin_table[angle_index];
                    let a = start + k;
                    let b = a + half;
                    let tr = wr * self.real[b] - wi * self.imag[b];
                    let ti = wr * self.imag[b] + wi * self.real[b];
                    self.real[b] = self.real[a] - tr;
                    self.imag[b] = self.imag[a] - ti;
                    self.real[a] += tr;
                    self.imag[a] += ti;
                }
            }
            size <<= 1;
        }

        // Textbook DFT magnitudes scaled by 4/N (equivalent to Swift's vDSP 2x DFT * 2/N).
        let scale = 4.0 / FFT_SIZE as f64;
        for (band, &(lo, hi)) in self.band_ranges.iter().enumerate() {
            let mut energy = 0.0;
            for bin in lo..hi {
                let v = (self.real[bin] * self.real[bin] + self.imag[bin] * self.imag[bin]).sqrt() * scale;
                energy += v * v;
            }
            let rms = (energy / (hi - lo) as f64).sqrt();
            out[band] = (rms * 7.5).powf(0.58).clamp(0.0, 1.0);
        }
        out
    }
}

// ------------------------------------------------------------------ analyser

// No slow envelope here: the bands sent to the page are instantaneous window
// energies (~42ms Hann window at 48kHz). A long release envelope smears 60–100ms
// syllable gaps into a plateau, which hides onsets and drops syllables. All
// visual smoothing and onset detection run on the client over these raw levels.

struct Analyser {
    sample_rate: f64,
    spectrum: Spectrum,
    ring: [f64; FFT_SIZE],
    write_index: usize,
    snapshot: [f64; FFT_SIZE],
    last_loud_at: Instant,
    last_input_at: Instant,
}

impl Analyser {
    fn new(sample_rate: f64) -> Self {
        let now = Instant::now();
        Self {
            sample_rate,
            spectrum: Spectrum::new(sample_rate),
            ring: [0.0; FFT_SIZE],
            write_index: 0,
            snapshot: [0.0; FFT_SIZE],
            last_loud_at: now.checked_sub(Duration::from_secs(5)).unwrap_or(now),
            last_input_at: now,
        }
    }

    fn ingest_mono(&mut self, samples: &[f32], channels: usize) {
        let n = samples.len() / channels;
        if n == 0 {
            return;
        }
        // Channel 0 (matches the Swift helper's `samples[index * stride]`).
        for i in 0..n {
            let s = samples[i * channels] as f64;
            self.ring[self.write_index] = s;
            self.write_index = (self.write_index + 1) % FFT_SIZE;
        }
        self.last_input_at = Instant::now();
    }

    fn feed_silence(&mut self, frames: usize) {
        if frames == 0 {
            return;
        }
        if frames >= FFT_SIZE {
            self.ring.fill(0.0);
            self.write_index = 0;
        } else {
            for _ in 0..frames {
                self.ring[self.write_index] = 0.0;
                self.write_index = (self.write_index + 1) % FFT_SIZE;
            }
        }
        self.last_input_at = Instant::now();
    }

    fn refresh_snapshot(&mut self) {
        let tail = FFT_SIZE - self.write_index;
        self.snapshot[..tail].copy_from_slice(&self.ring[self.write_index..]);
        self.snapshot[tail..].copy_from_slice(&self.ring[..self.write_index]);
    }

    fn frame(&mut self) -> String {
        let now = Instant::now();
        let idle = now.duration_since(self.last_input_at);
        if idle > IDLE_GAP {
            let frames = ((idle.as_secs_f64() * self.sample_rate) as usize).clamp(1, FFT_SIZE);
            self.feed_silence(frames);
        }

        self.refresh_snapshot();

        // Window-level RMS / peak follow syllables within a ~42ms window.
        let mut sum_sq = 0.0f64;
        let mut peak = 0.0f64;
        for &s in self.snapshot.iter() {
            sum_sq += s * s;
            peak = peak.max(s.abs());
        }
        let win_rms = (sum_sq / FFT_SIZE as f64).sqrt();
        if win_rms > 0.003 {
            self.last_loud_at = now;
        }

        let levels = self.spectrum.bands(&self.snapshot);
        let b: Vec<String> = levels.iter().map(|v| format!("{:.3}", round3(*v))).collect();
        let r = round3((win_rms * 3.0).min(1.0));
        let v = round3(peak.min(1.0));
        let active = if now.duration_since(self.last_loud_at) < Duration::from_millis(1200) { 1 } else { 0 };
        format!(
            "{{\"t\":{},\"b\":[{}],\"p\":[{}],\"r\":{},\"v\":{},\"s\":{}}}",
            now_ms(),
            b.join(","),
            b.join(","),
            r,
            v,
            active
        )
    }
}

fn main() {
    install_signals();

    // `silence_probe` MUST be false: flexaudio's default plays an audible tone
    // through the speakers after 5s of silence to probe permissions.
    let config = StreamConfig {
        kind: SourceKind::SystemLoopback,
        silence_probe: false,
        exclude_self: false,
        chunk_ms: 20,
        output: OutputFormat {
            sample_rate: OUTPUT_RATE,
            channels: OUTPUT_CHANNELS,
        },
        ..Default::default()
    };

    let mut stream = match flexaudio::open(config) {
        Ok(s) => s,
        Err(e) => emit_error("tap_open_failed", &format!("{e}")),
    };
    if let Err(e) = stream.start() {
        emit_error("start_failed", &format!("{e}"));
    }

    emit_raw(&format!(
        "{{\"ready\":1,\"engine\":\"rust\",\"rate\":{},\"channels\":{},\"bands\":{}}}",
        OUTPUT_RATE, OUTPUT_CHANNELS, BAND_COUNT
    ));

    let mut analyser = Analyser::new(OUTPUT_RATE as f64);
    let frame_interval = Duration::from_micros(1_000_000 / 30);
    let mut next_frame = Instant::now() + frame_interval;
    let channels = OUTPUT_CHANNELS as usize;

    while !STOP.load(Ordering::SeqCst) {
        while let Some(event) = stream.poll_event() {
            match event {
                Event::PermissionDenied { permission, detail } => {
                    stream.stop();
                    emit_error("tap_create_failed", &format!("{permission:?}: {detail}"));
                }
                Event::DeviceLost => {
                    stream.stop();
                    emit_error("device_invalidated", "capture device lost");
                }
                Event::TerminalError { error } => {
                    stream.stop();
                    emit_error("capture_failed", &format!("{error}"));
                }
                _ => {}
            }
        }

        while let Some(chunk) = stream.poll_chunk() {
            analyser.ingest_mono(&chunk.data, channels);
        }
        // Always yield/sleep briefly while waiting for the next frame so the
        // loop never busy-spins on non-blocking chunk polls.
        let now = Instant::now();
        if next_frame > now {
            std::thread::sleep((next_frame - now).min(Duration::from_millis(3)));
        }

        let now = Instant::now();
        if now >= next_frame {
            emit_raw(&analyser.frame());
            next_frame += frame_interval;
            if next_frame <= now {
                next_frame = now + frame_interval;
            }
        }
    }

    stream.stop();
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sine(freq: f64, sr: f64, n: usize) -> Vec<f64> {
        (0..n)
            .map(|i| (2.0 * std::f64::consts::PI * freq * i as f64 / sr).sin())
            .collect()
    }

    fn argmax(v: &[f64]) -> usize {
        let mut best = 0;
        for i in 1..v.len() {
            if v[i] > v[best] {
                best = i;
            }
        }
        best
    }

    #[test]
    fn band_mapping_matches_swift() {
        let sr = 48_000.0;
        let mut s = Spectrum::new(sr);
        // Golden values captured from the macOS vDSP helper.
        assert_eq!(argmax(&s.bands(&sine(60.0, sr, FFT_SIZE))), 0);
        assert_eq!(argmax(&s.bands(&sine(440.0, sr, FFT_SIZE))), 12);
        assert_eq!(argmax(&s.bands(&sine(1000.0, sr, FFT_SIZE))), 17);
        assert_eq!(argmax(&s.bands(&sine(8000.0, sr, FFT_SIZE))), 28);

        let b = s.bands(&sine(1000.0, sr, FFT_SIZE));
        assert!((b[17] - 1.0).abs() < 0.001, "1kHz band17 = {}", b[17]);
        assert!((b[16] - 0.5967).abs() < 0.005, "1kHz band16 = {}", b[16]);
    }

    #[test]
    fn short_gap_is_not_smoothed_away() {
        let mut a = Analyser::new(48_000.0);
        // Feed 300ms of a 300 Hz sine (band 8) into the ring via interleaved stereo.
        let mono = sine(300.0, 48_000.0, (0.3 * 48_000.0) as usize);
        let interleaved: Vec<f32> = mono.iter().flat_map(|&s| [s as f32, s as f32]).collect();
        a.ingest_mono(&interleaved, 2);
        a.refresh_snapshot();
        let peak_during = a.spectrum.bands(&a.snapshot);
        // 70ms of silence (3360 samples) must drop band 8 strongly.
        a.feed_silence(3360);
        a.refresh_snapshot();
        let gap_bands = a.spectrum.bands(&a.snapshot);
        assert!(gap_bands[8] < peak_during[8] * 0.5, "gap level {} should be < half of {}", gap_bands[8], peak_during[8]);
    }
}
