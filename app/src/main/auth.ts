import { execFile, spawn, type ChildProcess } from 'node:child_process'
import { existsSync } from 'node:fs'
import { promisify } from 'node:util'
import { z } from 'zod'

import { locateBinary } from './proxy.js'
import { stateStore, type AuthState } from './state.js'

const execFileAsync = promisify(execFile)

const AUTH_STATUS_TIMEOUT_MS = 10_000
const AUTH_LOGOUT_TIMEOUT_MS = 15_000
const AUTH_STDERR_TAIL_LIMIT = 2048

const authStatusSchema = z.object({
  signed_in: z.boolean(),
  expires_at: z.string().optional(),
  auth_file: z.string().optional()
})

let activeLoginProc: ChildProcess | undefined
let activeLoginPromise: Promise<void> | undefined
let loginCanceled = false
let authGeneration = 0
let signOutInFlight = 0

function setAuthState(next: AuthState): void {
  const current = stateStore.get().auth
  if (
    current.signedIn === next.signedIn &&
    current.signingIn === next.signingIn &&
    current.error === next.error
  ) {
    return
  }
  stateStore.set({ auth: next })
}

function parseStderrError(stderrTail: string): string {
  const lines = stderrTail
    .split('\n')
    .map((line) => line.trim())
    .filter(
      (line) =>
        line.length > 0 &&
        !line.startsWith('Opening browser') &&
        !line.startsWith('If the browser does not open') &&
        !line.startsWith('http://') &&
        !line.startsWith('https://')
    )
  return lines[lines.length - 1] ?? 'Sign-in did not complete. Please try again.'
}

async function readAuthStatusFromCli(): Promise<{ signedIn: boolean }> {
  const binary = locateBinary()
  if (!existsSync(binary)) {
    return { signedIn: false }
  }
  try {
    const { stdout } = await execFileAsync(binary, ['status', '--json'], {
      timeout: AUTH_STATUS_TIMEOUT_MS,
      env: { ...process.env }
    })
    const parsed = authStatusSchema.safeParse(JSON.parse(stdout))
    if (!parsed.success) {
      return { signedIn: false }
    }
    return { signedIn: parsed.data.signed_in }
  } catch (err) {
    console.warn('[auth] failed to read auth status:', err)
    return { signedIn: false }
  }
}

export async function refreshAuthStatus(): Promise<void> {
  if (activeLoginProc || activeLoginPromise || signOutInFlight > 0) {
    return
  }
  const generation = authGeneration
  const status = await readAuthStatusFromCli()
  if (generation !== authGeneration || activeLoginProc || activeLoginPromise || signOutInFlight > 0) {
    return
  }
  const current = stateStore.get().auth
  setAuthState({
    signedIn: status.signedIn,
    signingIn: false,
    error: status.signedIn ? undefined : current.error
  })
}

export function cancelSignIn(): void {
  if (!activeLoginProc && !activeLoginPromise) return
  loginCanceled = true
  if (!activeLoginProc) return
  try {
    activeLoginProc.kill('SIGTERM')
  } catch {
    // Ignore errors when process already exited.
  }
}

export async function signIn(): Promise<void> {
  if (activeLoginPromise) {
    return activeLoginPromise
  }

  authGeneration++

  const binary = locateBinary()
  if (!existsSync(binary)) {
    setAuthState({
      signedIn: false,
      signingIn: false,
      error: `Tinfoil proxy binary not found at ${binary}`
    })
    return
  }

  loginCanceled = false
  setAuthState({
    signedIn: stateStore.get().auth.signedIn,
    signingIn: true,
    error: undefined
  })

  const loginPromise = new Promise<void>((resolve) => {
    const proc = spawn(binary, ['login'], {
      stdio: ['ignore', 'pipe', 'pipe'],
      env: { ...process.env }
    })
    activeLoginProc = proc

    let stderrTail = ''
    proc.stderr?.setEncoding('utf8')
    proc.stderr?.on('data', (chunk: string) => {
      stderrTail = (stderrTail + chunk).slice(-AUTH_STDERR_TAIL_LIMIT)
    })

    let settled = false
    const finish = (errorMessage?: string): void => {
      if (settled) return
      settled = true
      if (activeLoginProc === proc) {
        activeLoginProc = undefined
      }
      void (async () => {
        try {
          if (loginCanceled) {
            return
          }
          const status = await readAuthStatusFromCli()
          if (loginCanceled) {
            return
          }
          setAuthState({
            signedIn: status.signedIn,
            signingIn: false,
            error: status.signedIn ? undefined : errorMessage
          })
        } finally {
          if (activeLoginPromise === loginPromise) {
            activeLoginPromise = undefined
          }
          resolve()
        }
      })()
    }

    proc.once('error', (err) => {
      finish(err.message)
    })

    proc.once('close', (code) => {
      if (code === 0) {
        finish(undefined)
      } else {
        finish(parseStderrError(stderrTail))
      }
    })
  })
  activeLoginPromise = loginPromise

  return loginPromise
}

export async function signOut(): Promise<void> {
  authGeneration++
  signOutInFlight++
  try {
    const pendingLogin = activeLoginPromise
    cancelSignIn()
    if (pendingLogin) {
      await pendingLogin
    }

    const binary = locateBinary()
    if (!existsSync(binary)) {
      setAuthState({
        signedIn: false,
        signingIn: false,
        error: `Tinfoil proxy binary not found at ${binary}`
      })
      return
    }

    try {
      await execFileAsync(binary, ['logout'], {
        timeout: AUTH_LOGOUT_TIMEOUT_MS,
        env: { ...process.env }
      })
      const status = await readAuthStatusFromCli()
      setAuthState({
        signedIn: status.signedIn,
        signingIn: false,
        error: undefined
      })
    } catch (err) {
      const message = err instanceof Error ? err.message : 'Could not sign out. Please try again.'
      console.warn('[auth] failed to sign out:', err)
      const status = await readAuthStatusFromCli()
      setAuthState({
        signedIn: status.signedIn,
        signingIn: false,
        error: message
      })
    }
  } finally {
    signOutInFlight--
  }
}
