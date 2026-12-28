/**
 * Host half of the Turn Rhythm bundle.
 *
 * Owns one native audio helper process, turns its JSONL frames into a
 * broadcast stream, and serves them to the page at `/turn-rhythm/stream`
 * over Server-Sent Events. The Client half only renders what arrives here, so
 * no page needs microphone or screen-capture permission.
 */
import { spawn } from 'node:child_process'
import { existsSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

export const inject = ['webServer']

const packageDir = dirname(fileURLToPath(import.meta.url))

/**
 * Resolves the prebuilt helper binary shipped inside this package.
 * `bin/darwin` holds a universal (arm64 + x86_64) build; `bin/win32` is x64.
 */
function helperPath(platform) {
  if (platform === 'darwin') return join(packageDir, 'bin', 'darwin', 'turn-rhythm-tap')
  if (platform === 'win32') return join(packageDir, 'bin', 'win32', 'turn-rhythm-tap.exe')
  return null
}

/**
 * Error codes reported by the helper itself that a retry cannot fix: the
 * permission is missing or the device does not exist. Retrying would respawn
 * the same failing process forever.
 */
const FATAL_CODES = new Set([
  'tap_create_failed',
  'tap_open_failed',
  'capture_failed',
  'aggregate_failed',
  'initialize_failed',
  'no_default_device',
  'unsupported_platform',
  'helper_missing',
  // Windows helper: retrying cannot fix these either. device_invalidated is
  // deliberately absent — that one recovers by restarting the helper.
  'audioclient_failed',
  'capture_client_failed',
  'com_init_failed',
  'enumerator_failed',
  'mix_format_failed',
  'start_failed',
  'unsupported_format',
])

/**
 * Holds the current frame, the helper lifecycle, and the open stream
 * listeners. Restarting is handled here so the route stays a plain reader.
 */
class FrameHub {
  constructor(options = {}) {
    this.options = options
    this.latest = null
    this.lastFrameAt = 0
    this.ready = false
    this.error = null
    this.info = null
    this.listeners = new Set()
    this.child = null
    this.restartTimer = null
    this.stopping = false
    this.fatal = false
    this.startedAt = 0
    this.stderrTail = ''
    this.streams = 0
  }

  /** Starts the helper if it is not already running. */
  start() {
    if (this.child || this.stopping) return
    const platform = process.platform
    const binary = this.options.binaryPath ?? helperPath(platform)
    if (!binary) {
      this.report({ code: 'unsupported_platform', detail: platform })
      return
    }
    if (!existsSync(binary)) {
      this.report({ code: 'helper_missing', detail: binary })
      return
    }

    let child
    try {
      child = spawn(binary, [], { stdio: ['ignore', 'pipe', 'pipe'] })
    } catch (error) {
      this.report({ code: 'spawn_failed', detail: String(error?.message ?? error) })
      return
    }

    this.child = child
    this.startedAt = Date.now()
    this.error = null

    let buffer = ''
    child.stdout.setEncoding('utf8')
    child.stdout.on('data', (chunk) => {
      buffer += chunk
      // One frame per line; an incomplete tail waits for the next chunk.
      let newline = buffer.indexOf('\n')
      while (newline >= 0) {
        const line = buffer.slice(0, newline).trim()
        buffer = buffer.slice(newline + 1)
        if (line) this.accept(line)
        newline = buffer.indexOf('\n')
      }
      // Guard against a helper that never emits a newline.
      if (buffer.length > 1 << 20) buffer = ''
    })

    child.stderr.setEncoding('utf8')
    child.stderr.on('data', (chunk) => {
      this.stderrTail = `${this.stderrTail}${chunk}`.slice(-2000)
    })

    child.on('error', (error) => {
      this.report({ code: 'process_error', detail: String(error?.message ?? error) })
    })

    child.on('exit', (code, signal) => {
      this.child = null
      this.ready = false
      if (this.stopping) return
      if (this.fatal) {
        // The helper already explained why it cannot run; keep that reason.
        this.broadcastMeta()
        return
      }
      this.report({
        code: 'helper_exited',
        detail: `code=${code ?? 'null'} signal=${signal ?? 'none'}${this.stderrTail ? ` stderr=${this.stderrTail.trim()}` : ''}`,
      })
      this.scheduleRestart()
    })
  }

  /** Handles one JSONL line from the helper. */
  accept(line) {
    let frame
    try {
      frame = JSON.parse(line)
    } catch {
      return
    }

    if (frame?.e) {
      const code = String(frame.e)
      this.report({ code, detail: String(frame.d ?? '') })
      // A denied permission or a missing device is reported once, not retried.
      if (FATAL_CODES.has(code)) this.fatal = true
      return
    }

    if (frame?.ready) {
      this.ready = true
      this.error = null
      this.info = {
        engine: frame.engine ?? 'native',
        sampleRate: frame.rate ?? null,
        channels: frame.channels ?? null,
        bands: frame.bands ?? 32,
      }
      this.broadcastMeta()
      return
    }

    this.latest = frame
    this.lastFrameAt = Date.now()
    for (const listener of this.listeners) {
      try {
        listener(frame)
      } catch {
        // A broken response must not stop the others.
      }
    }
  }

  /** Records an error and wakes every stream so it can report the change. */
  report(error) {
    this.error = error
    this.ready = false
    this.broadcastMeta()
  }

  scheduleRestart() {
    if (this.restartTimer || this.stopping || this.fatal) return
    this.restartTimer = setTimeout(() => {
      this.restartTimer = null
      this.start()
    }, 3000)
    if (typeof this.restartTimer.unref === 'function') this.restartTimer.unref()
  }

  broadcastMeta() {
    for (const listener of this.listeners) {
      try {
        listener(null)
      } catch {
        // ignore
      }
    }
  }

  /** Reports the state sent to a newly connected page. */
  meta() {
    return {
      streams: this.streams,
      platform: process.platform,
      arch: process.arch,
      ready: this.ready,
      running: this.child !== null,
      error: this.error,
      info: this.info,
      uptimeMs: this.startedAt ? Date.now() - this.startedAt : 0,
    }
  }

  subscribe(onFrame) {
    this.listeners.add(onFrame)
    return () => this.listeners.delete(onFrame)
  }

  stop() {
    this.stopping = true
    if (this.restartTimer) {
      clearTimeout(this.restartTimer)
      this.restartTimer = null
    }
    if (this.child) {
      try {
        this.child.kill('SIGTERM')
      } catch {
        // already gone
      }
      this.child = null
    }
    this.listeners.clear()
  }
}

/**
 * Serves the SSE endpoint. Frames are forwarded as they arrive; a heartbeat
 * keeps idle sockets alive while the music is paused.
 */
function handleStream(req, res, hub) {
  hub.streams += 1
  res.writeHead(200, {
    'content-type': 'text/event-stream; charset=utf-8',
    'cache-control': 'no-cache, no-transform',
    connection: 'keep-alive',
    'x-accel-buffering': 'no',
  })
  res.write(`event: meta\ndata: ${JSON.stringify(hub.meta())}\n\n`)

  const unsubscribe = hub.subscribe((frame) => {
    // A null frame announces a lifecycle or error change, not audio data.
    if (frame === null) {
      res.write(`event: meta\ndata: ${JSON.stringify(hub.meta())}\n\n`)
      return
    }
    res.write(`data: ${JSON.stringify(frame)}\n\n`)
  })

  const heartbeat = setInterval(() => {
    res.write(': ping\n\n')
  }, 15_000)
  if (typeof heartbeat.unref === 'function') heartbeat.unref()

  let closed = false
  const cleanup = () => {
    if (closed) return
    closed = true
    hub.streams -= 1
    clearInterval(heartbeat)
    unsubscribe()
  }
  req.on('close', cleanup)
  res.on('close', cleanup)
}

export function apply(ctx, config = {}) {
  const hub = new FrameHub({ binaryPath: config.binaryPath })
  const enabled = config.enabled !== false

  ctx.effect(() => {
    if (!enabled) return () => {}
    hub.start()
    return () => hub.stop()
  })

  // The spectrum carries no user data and the server binds loopback only, so
  // these routes admit anonymous readers; a `required` route would answer 401
  // to the page's own stream request.
  ctx.effect(() =>
    ctx.webServer.register({
      kind: 'exact',
      path: '/turn-rhythm/stream',
      auth: 'anonymous',
      handler: (req, res) => handleStream(req, res, hub),
    }),
  )

  ctx.effect(() =>
    ctx.webServer.register({
      kind: 'exact',
      path: '/turn-rhythm/status',
      auth: 'anonymous',
      handler: (req, res) => {
        const body = JSON.stringify({ ...hub.meta(), lastFrameAt: hub.lastFrameAt })
        res.writeHead(200, {
          'content-type': 'application/json; charset=utf-8',
          'cache-control': 'no-store',
        })
        res.end(body)
      },
    }),
  )
}
