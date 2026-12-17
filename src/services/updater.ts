import { isMyGo } from 'mygo-runtime';
import { events, UpdaterService } from '../../mygo';
import type { UpdateInfo, UpdateProgressEvent, UpdateStatus } from '../../mygo';

export type { UpdateInfo, UpdateProgressEvent, UpdateStatus };

/** 自动更新本机偏好。 */
export interface UpdatePreferences {
  /** 启动后是否静默检查一次新版本（默认开启）。 */
  autoCheck: boolean;
}

export const DEFAULT_UPDATE_PREFERENCES: UpdatePreferences = {
  autoCheck: true,
};

const STORAGE_KEY = 'aura-mail:auto-update-preferences';
const CHANGE_EVENT = 'aura-mail:auto-update-preferences-changed';

export function loadUpdatePreferences(): UpdatePreferences {
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY);
    if (!raw) return { ...DEFAULT_UPDATE_PREFERENCES };
    const parsed = JSON.parse(raw) as Partial<UpdatePreferences>;
    return { autoCheck: parsed?.autoCheck !== false };
  } catch {
    return { ...DEFAULT_UPDATE_PREFERENCES };
  }
}

export function saveUpdatePreferences(next: UpdatePreferences): UpdatePreferences {
  const normalized: UpdatePreferences = { autoCheck: next.autoCheck !== false };
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(normalized));
  } catch {
    // 忽略受限存储环境异常
  }
  window.dispatchEvent(new CustomEvent<UpdatePreferences>(CHANGE_EVENT, { detail: normalized }));
  return normalized;
}

const UNSUPPORTED_STATUS: UpdateStatus = {
  currentVersion: '',
  enabled: false,
  disabledReason: '仅在 Aura Mail 桌面客户端中支持自动更新。',
  available: false,
  checkedAt: 0,
};

/** 自动更新绑定的前端封装：浏览器预览时优雅降级，桌面端直接调用 Go 侧 mygo.Updater 包装服务。 */
export const updaterClient = {
  async getStatus(): Promise<UpdateStatus> {
    if (!isMyGo()) return { ...UNSUPPORTED_STATUS };
    return UpdaterService.getStatus();
  },

  async check(): Promise<UpdateStatus> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中检查更新');
    return UpdaterService.check();
  },

  async downloadAndInstall(): Promise<void> {
    if (!isMyGo()) throw new Error('请在 Aura Mail 桌面客户端中安装更新');
    await UpdaterService.downloadAndInstall();
  },

  async restartToUpdate(): Promise<void> {
    if (!isMyGo()) return;
    await UpdaterService.restartToUpdate();
  },

  onProgress(listener: (event: UpdateProgressEvent) => void): () => void {
    if (!isMyGo()) return () => {};
    return events.updateProgress.on(listener);
  },
};
