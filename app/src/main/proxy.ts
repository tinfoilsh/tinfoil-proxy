import { spawn, type ChildProcessByStdio } from 'node:child_process'
import type { Readable, Writable } from 'node:stream'
import { existsSync } from 'node:fs'
import { join } from 'node:path'
import { app } from 'electron'
import { z } from 'zod'

import { PROXY_LISTEN_HOST } from './constants.js'
import { stateStore, type ProxyState } from './state.js'

const PROXY_STOP_GRACE_MS = 3000
const STDERR_TAIL_LIMIT = 4096
const READY_TIMEOUT_MS = 30000
const PORT_IN_USE_PATTERN = /address already in use|EADDRINUSE/i

type CliProcess = ChildProcessByStdio<Writable, Readable, Readable>

const verificationSchema = z.object({
  enclave: z.string().min(1),
  repo: z.string().min(1),
  project: z.string(),
  release_tag: z.string(),
  release_digest: z.string().min(1),
  platform: z.string().min(1),
  tls_key_fingerprint: z.string(),
  verified_at: z.string().min(1),
  expires_at: z.string().min(1)
})

type Verification = z.infer<typeof verificationSchema>

interface ReadyMessage {
  event: 'ready'
  listen: string
  verification: Verification
}

interface TokensMessage {
  event: 'tokens'
  upstreamed: number
  downstreamed: number
}

interface InvalidReadyMessage {
  event: 'invalid-ready'
  error: string
}

interface VerificationMessage {
  event: 'verification'
  verification: Verification
}

interface InvalidVerificationMessage {
  event: 'invalid-verification'
  error: string
}

type ProxyMessage = ReadyMessage | TokensMessage | InvalidReadyMessage | VerificationMessage | InvalidVerificationMessage

let child: CliProcess | undefined
let intentionalShutdown = false
let stopWaiter: Promise<void> | undefined

function binaryFileName(): string {
  return process.platform === 'win32' ? 'tinfoil-proxy.exe' : 'tinfoil-proxy'
}

export function locateBinary(): string {
  const name = binaryFileName()
  const candidates: string[] = []
  if (app.isPackaged) {
    candidates.push(join(process.resourcesPath, 'bin', name))
  } else {
    candidates.push(join(app.getAppPath(), 'resources', 'bin', name))
    candidates.push(join(app.getAppPath(), '..', name))
  }
  for (const candidate of candidates) {
    if (existsSync(candidate)) return candidate
  }
  return candidates[0] ?? name
}

export function proxyEndpoint(port: number): string {
  return `http://${PROXY_LISTEN_HOST}:${port}/v1`
}

export function verificationDocumentEndpoint(port: number): string {
  return `http://${PROXY_LISTEN_HOST}:${port}/verification-document`
}

function verifiedState(verification: Verification): Partial<ProxyState> {
  return {
    enclave: verification.enclave,
    releaseTag: verification.release_tag,
    platform: verification.platform,
    verifiedAt: verification.verified_at
  }
}

function setProxyState(partial: Partial<ProxyState>): void {
  const current = stateStore.get().proxy
  stateStore.set({ proxy: { ...current, ...partial } })
}

function attachLogging(
  proc: CliProcess,
  sink: { stderrTail: string },
  onStdoutLine: (line: string) => void
): void {
  proc.stdout.setEncoding('utf8')
  proc.stderr.setEncoding('utf8')
  let stdoutBuffer = ''
  proc.stdout.on('data', (chunk: string) => {
    stdoutBuffer += chunk
    let newlineIndex = stdoutBuffer.indexOf('\n')
    while (newlineIndex !== -1) {
      const line = stdoutBuffer.slice(0, newlineIndex).trim()
      stdoutBuffer = stdoutBuffer.slice(newlineIndex + 1)
      if (line.length > 0) {
        console.log('[tinfoil]', line)
        onStdoutLine(line)
      }
      newlineIndex = stdoutBuffer.indexOf('\n')
    }
  })
  proc.stderr.on('data', (chunk: string) => {
    sink.stderrTail = (sink.stderrTail + chunk).slice(-STDERR_TAIL_LIMIT)
    for (const line of chunk.split('\n')) {
      if (line.trim().length > 0) console.warn('[tinfoil]', line)
    }
  })
}

function isTokenCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

function parseProxyLine(line: string): ProxyMessage | null {
  if (!line.startsWith('{')) return null
  try {
    const parsed = JSON.parse(line) as Record<string, unknown>
    if (parsed.event === 'ready') {
      if (typeof parsed.listen !== 'string') {
        return { event: 'invalid-ready', error: 'proxy ready message is missing required fields' }
      }
      const verification = verificationSchema.safeParse(parsed.verification)
      if (!verification.success) {
        const issue = verification.error.issues[0]
        const field = issue?.path.join('.') || 'verification'
        return {
          event: 'invalid-ready',
          error: `verification schema mismatch at ${field}: ${issue?.message ?? 'invalid value'}`
        }
      }
      return { event: 'ready', listen: parsed.listen, verification: verification.data }
    }
    if (
      parsed.event === 'tokens' &&
      isTokenCount(parsed.upstreamed) &&
      isTokenCount(parsed.downstreamed)
    ) {
      return {
        event: 'tokens',
        upstreamed: parsed.upstreamed,
        downstreamed: parsed.downstreamed
      }
    }
    if (parsed.event === 'verification') {
      const verification = verificationSchema.safeParse(parsed.verification)
      if (!verification.success) {
        const issue = verification.error.issues[0]
        const field = issue?.path.join('.') || 'verification'
        return {
          event: 'invalid-verification',
          error: `updated verification schema mismatch at ${field}: ${issue?.message ?? 'invalid value'}`
        }
      }
      return { event: 'verification', verification: verification.data }
    }
  } catch {
    // Not a JSON line; ignore.
  }
  return null
}

async function waitForExit(proc: CliProcess): Promise<void> {
  return new Promise<void>((resolve) => {
    if (proc.exitCode !== null) {
      resolve()
      return
    }
    proc.once('exit', () => resolve())
  })
}

export async function startProxy(
  port: number,
  allowedHosts: string[] = []
): Promise<{ port: number; endpoint: string } | null> {
  if (child) {
    await stopProxy()
  }

  const binary = locateBinary()
  if (!existsSync(binary)) {
    const message = `Tinfoil proxy binary not found at ${binary}`
    setProxyState({
      enabled: true,
      running: false,
      verifying: false,
      verified: false,
      port,
      allowedHosts,
      upstreamedTokens: 0,
      downstreamedTokens: 0,
      enclave: undefined,
      lastError: message
    })
    return null
  }

  intentionalShutdown = false
  const args = ['-p', String(port), '-b', PROXY_LISTEN_HOST, '--handshake']
  for (const host of allowedHosts) {
    args.push('--allowed-host', host)
  }
  const proc = spawn(binary, args, {
    stdio: ['pipe', 'pipe', 'pipe'],
    env: { ...process.env }
  }) as CliProcess
  const logSink = { stderrTail: '' }
  let acceptedRepo: string | undefined
  let acceptedProject: string | undefined

  setProxyState({
    enabled: true,
    running: false,
    verifying: true,
    verified: false,
    port,
    allowedHosts,
    upstreamedTokens: 0,
    downstreamedTokens: 0,
    enclave: undefined,
    lastError: undefined
  })

  let readyResolved = false
  let readyTimer: NodeJS.Timeout | undefined
  const settleReady = (
    fn: () => void,
    cleanup: () => void
  ): void => {
    if (readyResolved) return
    readyResolved = true
    if (readyTimer) clearTimeout(readyTimer)
    cleanup()
    fn()
  }

  const readyPromise = new Promise<ReadyMessage>((resolve, reject) => {
    const onEarlyExit = (code: number | null, signal: NodeJS.Signals | null): void => {
      settleReady(
        () => {
          const portInUse = PORT_IN_USE_PATTERN.test(logSink.stderrTail)
          const reason = portInUse
            ? `Port ${port} is already in use. Stop the other process or choose a different port.`
            : `Tinfoil proxy exited before reporting ready (${signal ?? `code ${code ?? 0}`})`
          reject(new Error(reason))
        },
        () => {}
      )
    }

    readyTimer = setTimeout(() => {
      settleReady(
        () => reject(new Error('proxy did not report ready within timeout')),
        () => proc.off('close', onEarlyExit)
      )
    }, READY_TIMEOUT_MS)

    proc.once('close', onEarlyExit)

    attachLogging(proc, logSink, (line) => {
      const message = parseProxyLine(line)
      if (!message) return
      if (message.event === 'invalid-verification') {
        if (child === proc && proc.exitCode === null) {
          setProxyState({ verified: false, lastError: message.error })
          proc.kill('SIGTERM')
        }
        return
      }
      if (message.event === 'verification') {
        if (child !== proc || proc.exitCode !== null || !acceptedRepo) return
        if (
          message.verification.repo !== acceptedRepo ||
          message.verification.project !== acceptedProject
        ) {
          setProxyState({
            verified: false,
            lastError: 'Updated verification does not match the running proxy'
          })
          proc.kill('SIGTERM')
          return
        }
        setProxyState(verifiedState(message.verification))
        return
      }
      if (message.event === 'invalid-ready') {
        settleReady(
          () => reject(new Error(message.error)),
          () => proc.off('close', onEarlyExit)
        )
        return
      }
      if (message.event === 'tokens') {
        if (child !== proc || proc.exitCode !== null) return
        setProxyState({
          upstreamedTokens: message.upstreamed,
          downstreamedTokens: message.downstreamed
        })
        return
      }
      settleReady(
        () => resolve(message),
        () => proc.off('close', onEarlyExit)
      )
    })
  })

  proc.on('exit', () => {
    if (child === proc) child = undefined
  })

  proc.on('close', (code, signal) => {
    if (child !== undefined && child !== proc) return
    const wasIntentional = intentionalShutdown
    if (wasIntentional) {
      setProxyState({ running: false, verifying: false, verified: false, lastError: undefined })
      return
    }
    const portInUse = PORT_IN_USE_PATTERN.test(logSink.stderrTail)
    const message = portInUse
      ? `Port ${port} is already in use. Stop the other process or choose a different port.`
      : `Tinfoil proxy exited unexpectedly (${signal ?? `code ${code ?? 0}`})`
    const existingError = stateStore.get().proxy.lastError
    setProxyState({
      running: false,
      verifying: false,
      verified: false,
      lastError: existingError ?? message
    })
  })

  proc.on('error', (err) => {
    if (child !== undefined && child !== proc) return
    child = undefined
    setProxyState({ running: false, verifying: false, verified: false, lastError: err.message })
  })

  child = proc

  let ready: ReadyMessage
  try {
    ready = await readyPromise
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err)
    const existingError = stateStore.get().proxy.lastError
    setProxyState({
      running: false,
      verifying: false,
      verified: false,
      lastError: existingError ?? message
    })
    sendSignal(proc, 'abort')
    return null
  }

  if (child !== proc || proc.exitCode !== null) {
    return null
  }

  if (ready.listen !== `${PROXY_LISTEN_HOST}:${port}`) {
    setProxyState({
      running: false,
      verifying: false,
      verified: false,
      lastError: 'Proxy is not listening on the requested address'
    })
    sendSignal(proc, 'abort')
    return null
  }

  // The desktop app ships and trusts this proxy binary as its verifier.
  acceptedRepo = ready.verification.repo
  acceptedProject = ready.verification.project
  sendSignal(proc, 'go')
  setProxyState({
    running: true,
    verifying: false,
    verified: true,
    lastError: undefined,
    ...verifiedState(ready.verification)
  })
  return { port, endpoint: proxyEndpoint(port) }
}

function sendSignal(proc: CliProcess, signal: 'go' | 'abort'): void {
  try {
    if (!proc.stdin.destroyed && proc.stdin.writable) {
      proc.stdin.write(`${signal}\n`)
      proc.stdin.end()
    }
  } catch (err) {
    console.warn('[tinfoil] failed to send handshake signal:', err)
  }
}

export async function stopProxy(): Promise<void> {
  const proc = child
  if (!proc) return
  if (stopWaiter) return stopWaiter
  intentionalShutdown = true
  stopWaiter = (async () => {
    try {
      proc.kill('SIGTERM')
      const settled = await Promise.race([
        waitForExit(proc),
        new Promise<'timeout'>((resolve) => setTimeout(() => resolve('timeout'), PROXY_STOP_GRACE_MS))
      ])
      if (settled === 'timeout' && proc.exitCode === null) {
        proc.kill('SIGKILL')
        await waitForExit(proc)
      }
    } finally {
      stopWaiter = undefined
    }
  })()
  return stopWaiter
}

export function isProxyRunning(): boolean {
  return child !== undefined && child.exitCode === null
}
