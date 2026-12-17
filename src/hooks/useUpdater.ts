import { useCallback, useEffect, useRef, useState } from 'react';
import { isMyGo } from 'mygo-runtime';
import {
  loadUpdatePreferences,
  saveUpdatePreferences,
  updaterClient,
  type UpdateProgressEvent,
  type UpdateStatus,
} from '../services/updater';

interface UseUpdaterOptions {
  /** 检测到新版本时回调（例如静默检查后弹出轻提示）。 */
  onUpdateFound?: (status: UpdateStatus) => void;
  /** 上次更新启动失败已自动回滚时回调一次。 */
  onRolledBack?: (version: string) => void;
}

export interface UseUpdaterResult {
  status: UpdateStatus | null;
  checking: boolean;
  installing: boolean;
  progress: UpdateProgressEvent | null;
  checkError: string | null;
  installError: string | null;
  autoCheck: boolean;
  /** 新版本已安装待重启。 */
  installedReady: boolean;
  setAutoCheck: (on: boolean) => void;
  refreshStatus: () => Promise<UpdateStatus | null>;
  checkForUpdates: (options?: { silent?: boolean }) => Promise<UpdateStatus | null>;
  downloadAndInstall: () => Promise<void>;
  restartToUpdate: () => void;
}

const SILENT_CHECK_DELAY_MS = 2500;
const RELAUNCH_DELAY_MS = 900;

function updateErrorMessage(err: unknown, fallback: string): string {
  if (err instanceof Error && err.message.trim()) return err.message.trim();
  if (typeof err === 'string' && err.trim()) return err.trim();
  return fallback;
}

/** 管理应用内自动更新状态：启动后静默检查（可关闭）、手动检查、下载进度、安装与重启。 */
export function useUpdater(options: UseUpdaterOptions = {}): UseUpdaterResult {
  const [status, setStatus] = useState<UpdateStatus | null>(null);
  const [checking, setChecking] = useState(false);
  const [installing, setInstalling] = useState(false);
  const [progress, setProgress] = useState<UpdateProgressEvent | null>(null);
  const [checkError, setCheckError] = useState<string | null>(null);
  const [installError, setInstallError] = useState<string | null>(null);
  const [autoCheck, setAutoCheckState] = useState<boolean>(() => loadUpdatePreferences().autoCheck);

  const checkingRef = useRef(false);
  const installingRef = useRef(false);
  const optionsRef = useRef(options);
  optionsRef.current = options;
  const rolledBackNotifiedRef = useRef(false);
  const restartTimerRef = useRef<number | null>(null);

  const applyStatus = useCallback((next: UpdateStatus) => {
    setStatus(next);
    if (next.rolledBack && !rolledBackNotifiedRef.current) {
      rolledBackNotifiedRef.current = true;
      optionsRef.current.onRolledBack?.(next.rolledBack);
    }
  }, []);

  const refreshStatus = useCallback(async (): Promise<UpdateStatus | null> => {
    try {
      const next = await updaterClient.getStatus();
      // 检查或安装进行中时，避免较早的状态查询覆盖最新结果
      if (!checkingRef.current && !installingRef.current) applyStatus(next);
      return next;
    } catch {
      return null;
    }
  }, [applyStatus]);

  const checkForUpdates = useCallback(
    async (checkOptions: { silent?: boolean } = {}): Promise<UpdateStatus | null> => {
      if (!isMyGo()) {
        if (!checkOptions.silent) setCheckError('请在 Aura Mail 桌面客户端中检查更新');
        return null;
      }
      if (checkingRef.current || installingRef.current) return null;
      checkingRef.current = true;
      setChecking(true);
      setCheckError(null);
      setInstallError(null);
      try {
        const next = await updaterClient.check();
        applyStatus(next);
        if (next.available && next.update) {
          optionsRef.current.onUpdateFound?.(next);
        }
        return next;
      } catch (err) {
        if (!checkOptions.silent) {
          setCheckError(updateErrorMessage(err, '检查更新失败，请稍后重试'));
        }
        return null;
      } finally {
        checkingRef.current = false;
        setChecking(false);
      }
    },
    [applyStatus]
  );

  const downloadAndInstall = useCallback(async () => {
    if (!isMyGo()) {
      setInstallError('请在 Aura Mail 桌面客户端中安装更新');
      return;
    }
    if (installingRef.current || checkingRef.current) return;
    installingRef.current = true;
    setInstalling(true);
    setInstallError(null);
    setProgress({ downloaded: 0, total: 0, percent: 0 });
    try {
      await updaterClient.downloadAndInstall();
      const next = await updaterClient.getStatus();
      applyStatus(next);
      setProgress((prev) => {
        const total = prev?.total ?? 0;
        return { downloaded: total, total, percent: 1 };
      });
      // 安装完成后自动重启到新版本；界面同时提供「立即重启」按钮
      restartTimerRef.current = window.setTimeout(() => {
        restartTimerRef.current = null;
        void updaterClient.restartToUpdate();
      }, RELAUNCH_DELAY_MS);
    } catch (err) {
      setInstallError(updateErrorMessage(err, '下载或安装更新失败，当前版本未受影响，请稍后重试'));
      setProgress(null);
    } finally {
      installingRef.current = false;
      setInstalling(false);
    }
  }, [applyStatus]);

  const restartToUpdate = useCallback(() => {
    if (restartTimerRef.current !== null) {
      window.clearTimeout(restartTimerRef.current);
      restartTimerRef.current = null;
    }
    void updaterClient.restartToUpdate();
  }, []);

  const setAutoCheck = useCallback((on: boolean) => {
    const next = saveUpdatePreferences({ autoCheck: on });
    setAutoCheckState(next.autoCheck);
  }, []);

  // 订阅下载进度事件
  useEffect(() => {
    if (!isMyGo()) return;
    return updaterClient.onProgress((event) => setProgress(event));
  }, []);

  // 启动后读取当前版本状态，并在开启偏好时静默检查一次更新
  useEffect(() => {
    let cancelled = false;
    let timer: number | null = null;
    void refreshStatus().then((current) => {
      if (cancelled || !current || !current.enabled || !isMyGo()) return;
      if (!loadUpdatePreferences().autoCheck) return;
      timer = window.setTimeout(() => {
        if (!cancelled) void checkForUpdates({ silent: true });
      }, SILENT_CHECK_DELAY_MS);
    });
    return () => {
      cancelled = true;
      if (timer !== null) window.clearTimeout(timer);
    };
  }, [checkForUpdates, refreshStatus]);

  // 应用卸载前清理待执行的重启定时器
  useEffect(
    () => () => {
      if (restartTimerRef.current !== null) {
        window.clearTimeout(restartTimerRef.current);
        restartTimerRef.current = null;
      }
    },
    []
  );

  const installedVersion = status?.installedVersion ?? '';
  const installedReady =
    !installing && installedVersion !== '' && status?.update?.version === installedVersion;

  return {
    status,
    checking,
    installing,
    progress,
    checkError,
    installError,
    autoCheck,
    installedReady,
    setAutoCheck,
    refreshStatus,
    checkForUpdates,
    downloadAndInstall,
    restartToUpdate,
  };
}
