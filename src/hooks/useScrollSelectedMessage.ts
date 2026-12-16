import { useLayoutEffect } from 'react';

/** 选中项变化，或这份列表的内容真正到达之后，把对应行滚进可视区。 */
export function useScrollSelectedMessage(selectedMessageId: string | null, scrollToken: string) {
  useLayoutEffect(() => {
    if (!selectedMessageId) return;
    let cancelled = false;
    const scroll = () => {
      if (cancelled) return false;
      const el = document.querySelector<HTMLElement>(
        `[data-msg-id="${CSS.escape(selectedMessageId)}"]`
      );
      if (!el) return false;
      el.scrollIntoView({ block: 'nearest' });
      return true;
    };
    if (scroll()) {
      return () => {
        cancelled = true;
      };
    }
    const frame = requestAnimationFrame(() => {
      scroll();
    });
    return () => {
      cancelled = true;
      cancelAnimationFrame(frame);
    };
  }, [selectedMessageId, scrollToken]);
}
