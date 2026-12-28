/**
 * Client half of the Turn Rhythm bundle.
 *
 * Drives DSH's own turn-navigation ticks (the vertical rail beside the
 * transcript) with the spectrum frames the Host pushes over SSE. It does not
 * draw a rail of its own: each existing turn mark is stretched in place, so
 * the original bar is what moves.
 *
 * The rail has no slot of its own, so the marks are located through their
 * DOM contract — the turn buttons carry `data-index` inside their `<nav>`.
 * A stylesheet scoped to a `data-turn-rhythm-rail` attribute this plugin
 * puts on that nav (removed on unload) turns a per-button CSS variable into
 * the mark's length; colour states stay DSH's own.
 *
 * Level shaping borrows three well-known ideas:
 *  - spectral-flux onset detection (librosa's onset_strength, aubio): the sum
 *    of positive band-to-band energy changes triggers a decaying pulse, so a
 *    kick reads as a kick instead of a slow swell;
 *  - per-band automatic gain (as in audioMotion-analyzer's sensitivity /
 *    weighting): each tick is normalised by its own recent peak, so quiet
 *    high bands (music's natural spectral tilt) still use the whole rail;
 *  - the attack/release envelope and smoothing of Web Audio's AnalyserNode.
 */
window.__ModuleLoader__.load({
  id: 'dsh-turn-rhythm',
  factory(require) {
    const React = require('react')
    const h = React.createElement

    const STREAM_PATH = '/turn-rhythm/stream'
    const BAND_COUNT = 32
    /** Turn marks are fixed-pitch 10px rows (TurnNavigator's TURN_SPACING_PX). */
    const TICK_PITCH_PX = 10
    const RAIL_ATTR = 'data-turn-rhythm-rail'
    /** Stop driving the marks when no frame arrived for this long. */
    const STALE_AFTER_MS = 1500

    /**
     * Length mapping. Level carries the syllable body (so sustained syllables
     * stay lit and quiet syllables still move the bar), while the onset pulse
     * only adds attack snap. Without level weight a syllable without a sharp
     * transient gets dropped between pulses.
     */
    const IDLE_SCALE = 0.6
    const IDLE_SCALE_ACTIVE = 1
    const SCALE_BASE = 0.50
    const SCALE_LEVEL_GAIN = 0.90
    const SCALE_PULSE_GAIN = 0.35
    const SCALE_ACTIVE_BASE = 1.0
    const SCALE_ACTIVE_GAIN = 0.22
    /** 20px-wide mark inside a 28px frame. */
    const SCALE_MAX = 1.25
    /** Envelope coefficients per animation frame (≈60fps): dips in 60ms gaps. */
    const ATTACK = 0.40
    const RELEASE = 0.28
    /** Onset pulse decay per frame (~100ms half-life). */
    const PULSE_DECAY = 0.94
    /** AGC ceiling leaves 20% headroom so quiet and loud syllables differ. */
    const AGC_DECAY = 0.9995
    const AGC_HEADROOM = 1.2
    /** Below this a band is treated as silence (no gain blow-up). */
    const AGC_FLOOR = 0.04

    /**
     * Holds the newest spectrum frame. Frames arrive at ~30fps; the animation
     * loop shapes them at display rate without extra network traffic.
     */
    function createSignal() {
      const state = {
        target: new Array(BAND_COUNT).fill(0),
        active: false,
        connected: false,
        lastFrameAt: 0,
      }
      return {
        state,
        push(frame) {
          if (!Array.isArray(frame?.b)) return
          for (let index = 0; index < BAND_COUNT; index += 1) {
            const value = Number(frame.b[index])
            state.target[index] = Number.isFinite(value) ? Math.min(1, Math.max(0, value)) : 0
          }
          state.active = frame.s === 1
          state.connected = true
          state.lastFrameAt = Date.now()
        },
        setConnected(connected) {
          state.connected = connected
        },
      }
    }

    /** Opens the SSE stream and feeds the signal. */
    function useStream(signal) {
      React.useEffect(() => {
        if (typeof EventSource === 'undefined') return undefined
        let source
        let retryTimer
        let disposed = false

        const connect = () => {
          if (disposed) return
          try {
            source = new EventSource(STREAM_PATH)
          } catch {
            return
          }
          source.addEventListener('open', () => signal.setConnected(true))
          source.addEventListener('message', (event) => {
            try {
              signal.push(JSON.parse(event.data))
            } catch {
              // A malformed frame is ignored; the next one arrives shortly.
            }
          })
          source.addEventListener('error', () => {
            signal.setConnected(false)
            // EventSource retries on its own, but a closed stream needs a new one.
            if (source && source.readyState === EventSource.CLOSED) {
              source = undefined
              retryTimer = window.setTimeout(connect, 2000)
            }
          })
        }

        connect()
        return () => {
          disposed = true
          if (retryTimer) window.clearTimeout(retryTimer)
          if (source) source.close()
        }
      }, [signal])
    }

    /** Length follows the spectrum; colour states stay DSH's own. */
    const STYLE_TEXT = [
      `nav[${RAIL_ATTR}] button[data-index]::before {`,
      '  transition: transform 30ms linear, background-color 140ms ease;',
      '}',
      `nav[${RAIL_ATTR}] button[data-index]:not([aria-current="true"]):not(:hover):not(:focus-visible)::before {`,
      '  transform: translateY(-50%) scaleX(var(--hr-scale, 0.6));',
      '}',
      `nav[${RAIL_ATTR}] button[data-index][aria-current="true"]::before {`,
      '  transform: translateY(-50%) scaleX(var(--hr-scale-active, 1));',
      '}',
    ].join('\n')

    /**
     * Finds the turn marks, maps each to a slice of the spectrum, and writes
     * the shaped level onto the button as CSS variables.
     */
    function useRailDriver(signal) {
      React.useEffect(() => {
        let disposed = false
        let raf = 0
        let marks = []
        let total = 1
        let lastScan = 0

        // Per-turn dynamics, keyed by the turn index (stable across re-renders).
        const gain = new Map()
        const smooth = new Map()
        const previousBands = new Array(BAND_COUNT).fill(0)
        const deltaByBand = new Array(BAND_COUNT).fill(0)
        const fluxBaseline = new Map()
        const pulseByTurn = new Map()

        const scan = () => {
          const found = []
          const navs = new Set()
          for (const button of document.querySelectorAll('button[data-index]')) {
            const nav = button.closest('nav')
            if (!nav) continue
            navs.add(nav)
            found.push(button)
          }
          for (const nav of document.querySelectorAll(`nav[${RAIL_ATTR}]`)) {
            if (!navs.has(nav)) nav.removeAttribute(RAIL_ATTR)
          }
          for (const nav of navs) nav.setAttribute(RAIL_ATTR, '')

          marks = found
          // The virtualized container is sized to the full turn count, so its
          // height recovers the denominator even when marks are virtualized.
          const container = found[0]?.parentElement
          const height = container ? container.getBoundingClientRect().height : 0
          total = height > 0 ? Math.max(1, Math.round(height / TICK_PITCH_PX)) : 1
          if (total <= 1) {
            let highest = 0
            for (const button of found) {
              const index = Number(button.dataset.index)
              if (Number.isFinite(index) && index > highest) highest = index
            }
            total = Math.max(1, highest + 1)
          }
        }

        const frame = () => {
          if (disposed) return
          const now = Date.now()
          if (now - lastScan > 400) {
            lastScan = now
            scan()
          }

          const state = signal.state
          const stale = now - state.lastFrameAt > STALE_AFTER_MS
          const playing = !stale && state.active
          const raw = state.target

          if (!playing) {
            // Idle: hand the marks back to DSH's own resting lengths.
            fluxBaseline.clear()
            pulseByTurn.clear()
            previousBands.fill(0)
            for (const button of marks) {
              button.style.setProperty('--hr-scale', String(IDLE_SCALE))
              button.style.setProperty('--hr-scale-active', String(IDLE_SCALE_ACTIVE))
            }
            raf = window.requestAnimationFrame(frame)
            return
          }

          // Positive band-to-band energy change, one value per band.
          for (let index = 0; index < BAND_COUNT; index += 1) {
            const delta = raw[index] - previousBands[index]
            deltaByBand[index] = delta > 0 ? delta : 0
            previousBands[index] = raw[index]
          }

          for (const button of marks) {
            const turnIndex = Number(button.dataset.index)
            if (!Number.isFinite(turnIndex)) continue

            // One turn owns a slice of the 32 bands (all of it when only one).
            const low = Math.min(BAND_COUNT - 1, Math.floor((turnIndex * BAND_COUNT) / total))
            const high = Math.max(low + 1, Math.min(BAND_COUNT, Math.floor(((turnIndex + 1) * BAND_COUNT) / total)))
            let sum = 0
            for (let band = low; band < high; band += 1) sum += raw[band]
            const level = sum / (high - low)

            // Automatic gain: normalise by this tick's own recent peak so a
            // quiet high band still uses the full length range.
            const peak = Math.max(level, (gain.get(turnIndex) ?? 0) * AGC_DECAY)
            gain.set(turnIndex, peak)
            const target = peak < AGC_FLOOR ? 0 : Math.min(1, level / (peak * AGC_HEADROOM))

            const before = smooth.get(turnIndex) ?? 0
            const next = before + (target - before) * (target > before ? ATTACK : RELEASE)
            smooth.set(turnIndex, next)

            // Per-tick spectral flux computed on the unsmoothed band levels so
            // syllable attacks keep their transients.
            let flux = 0
            for (let band = low; band < high; band += 1) flux += deltaByBand[band]
            let baseline = fluxBaseline.get(turnIndex) ?? 0
            baseline += (flux - baseline) * (flux > baseline ? 0.25 : 0.015)
            fluxBaseline.set(turnIndex, baseline)
            let tickPulse = (pulseByTurn.get(turnIndex) ?? 0) * PULSE_DECAY
            if (flux > baseline * 1.2 + 0.04) tickPulse = 1
            pulseByTurn.set(turnIndex, tickPulse)

            const scale = Math.min(SCALE_MAX, SCALE_BASE + SCALE_LEVEL_GAIN * next + SCALE_PULSE_GAIN * tickPulse)
            const activeScale = Math.min(SCALE_MAX, SCALE_ACTIVE_BASE + SCALE_ACTIVE_GAIN * next)
            button.style.setProperty('--hr-scale', scale.toFixed(3))
            button.style.setProperty('--hr-scale-active', activeScale.toFixed(3))
          }

          raf = window.requestAnimationFrame(frame)
        }

        raf = window.requestAnimationFrame(frame)
        return () => {
          disposed = true
          if (raf) window.cancelAnimationFrame(raf)
          for (const nav of document.querySelectorAll(`nav[${RAIL_ATTR}]`)) {
            nav.removeAttribute(RAIL_ATTR)
          }
          for (const button of document.querySelectorAll('button[data-index]')) {
            button.style.removeProperty('--hr-scale')
            button.style.removeProperty('--hr-scale-active')
          }
        }
      }, [signal])
    }

    /** Invisible contribution: the stylesheet plus the animation driver. */
    function RhythmDriver() {
      const signal = React.useMemo(() => createSignal(), [])
      useStream(signal)
      useRailDriver(signal)
      return h('style', null, STYLE_TEXT)
    }

    return {
      inject: ['slots'],
      apply(ctx) {
        ctx.slots.inject('shell.overlay', () =>
          ctx.slots.register(
            { name: 'shell.overlay', id: 'turn-rhythm', order: 40 },
            RhythmDriver,
          ),
        )
      },
    }
  },
})


