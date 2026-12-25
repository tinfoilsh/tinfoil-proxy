import { contextBridge, ipcRenderer } from 'electron'

export interface ProxySnapshot {
  enabled: boolean
  running: boolean
  verifying: boolean
  verified: boolean
  port: number
  allowedHosts: string[]
  upstreamedTokens: number
  downstreamedTokens: number
  enclave?: string
  releaseTag?: string
  platform?: string
  verifiedAt?: string
  lastError?: string
}

export interface AuthSnapshot {
  signedIn: boolean
  signingIn?: boolean
  error?: string
}

export interface TrayStateSnapshot {
  endpoint?: string
  proxy: ProxySnapshot
  auth: AuthSnapshot
  launchAtLogin: boolean
  launchAtLoginSupported: boolean
  lastError?: string
}

const api = {
  getState: (): Promise<TrayStateSnapshot> => ipcRenderer.invoke('tray:getState'),
  signIn: (): Promise<TrayStateSnapshot> => ipcRenderer.invoke('tray:signIn'),
  signOut: (): Promise<TrayStateSnapshot> => ipcRenderer.invoke('tray:signOut'),
  copyEndpoint: (): Promise<string | null> => ipcRenderer.invoke('tray:copyEndpoint'),
  openVerificationDocument: (): Promise<boolean> =>
    ipcRenderer.invoke('tray:openVerificationDocument'),
  setProxyEnabled: (enabled: boolean): Promise<TrayStateSnapshot> =>
    ipcRenderer.invoke('tray:setProxyEnabled', enabled),
  setProxyPort: (port: number): Promise<TrayStateSnapshot> =>
    ipcRenderer.invoke('tray:setProxyPort', port),
  setAllowedHosts: (hosts: string[]): Promise<TrayStateSnapshot> =>
    ipcRenderer.invoke('tray:setAllowedHosts', hosts),
  setLaunchAtLogin: (enabled: boolean): Promise<TrayStateSnapshot> =>
    ipcRenderer.invoke('tray:setLaunchAtLogin', enabled),
  setCompactHeight: (height: number): Promise<void> =>
    ipcRenderer.invoke('tray:setCompactHeight', height),
  onStateChanged: (handler: (state: TrayStateSnapshot) => void): (() => void) => {
    const listener = (_event: Electron.IpcRendererEvent, state: TrayStateSnapshot) =>
      handler(state)
    ipcRenderer.on('tray:stateChanged', listener)
    return () => ipcRenderer.off('tray:stateChanged', listener)
  }
}

contextBridge.exposeInMainWorld('tinfoil', api)

export type TinfoilApi = typeof api
