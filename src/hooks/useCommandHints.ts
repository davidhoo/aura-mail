import { useEffect, useRef, useState } from 'react';

/**
 * 监听用户长按 macOS Command（Meta）键，用于柔和浮现全局快捷键提示。
 * - 短按或快速组合键（如 ⌘C、⌘V、⌘K）不会触发，避免界面闪烁；
 * - 持续按住超过 delayMs 后展示，松开 Meta、按下其他键或窗口失焦时立即隐藏。
 */
export function useCommandHints(delayMs = 320): boolean {
  const [visible, setVisible] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    const clearTimer = () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
        timerRef.current = null;
      }
    };

    const hide = () => {
      clearTimer();
      setVisible(false);
    };

    const onKeyDown = (e: KeyboardEvent) => {
      // 中文输入法组合态下不触发快捷键提示
      if (e.isComposing || e.keyCode === 229) {
        hide();
        return;
      }
      // 仅在单独按下 Meta 键时启动长按计时
      if (e.key === 'Meta' && !e.ctrlKey && !e.altKey && !e.shiftKey) {
        if (e.repeat || timerRef.current !== null) return;
        timerRef.current = window.setTimeout(() => {
          timerRef.current = null;
          setVisible(true);
        }, delayMs);
        return;
      }
      // 按下任意其他按键（执行快捷键或正常输入）立即取消/隐藏
      hide();
    };

    const onKeyUp = (e: KeyboardEvent) => {
      if (e.key === 'Meta' || !e.metaKey) {
        hide();
      }
    };

    const onVisibilityChange = () => {
      if (document.hidden) hide();
    };

    window.addEventListener('keydown', onKeyDown, true);
    window.addEventListener('keyup', onKeyUp, true);
    window.addEventListener('blur', hide);
    document.addEventListener('visibilitychange', onVisibilityChange);

    return () => {
      clearTimer();
      window.removeEventListener('keydown', onKeyDown, true);
      window.removeEventListener('keyup', onKeyUp, true);
      window.removeEventListener('blur', hide);
      document.removeEventListener('visibilitychange', onVisibilityChange);
    };
  }, [delayMs]);

  return visible;
}
