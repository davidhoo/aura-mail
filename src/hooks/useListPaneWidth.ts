import React, { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';

export const LIST_PANE_STORAGE_KEY = 'aura-mail.list-pane-width.v1';
export const LIST_PANE_MIN_COMPACT = 356;
export const LIST_PANE_MIN_XL = 392;
export const LIST_PANE_XL_BREAKPOINT = 1280;
export const DETAIL_PANE_MIN_WIDTH = 360;

/** 根据当前视口宽度返回列表栏最小宽度（与原响应式宽度 w-[356px] xl:w-[392px] 对齐）。 */
export function getMinListPaneWidth(viewportWidth: number): number {
  return viewportWidth >= LIST_PANE_XL_BREAKPOINT
    ? LIST_PANE_MIN_XL
    : LIST_PANE_MIN_COMPACT;
}

/** 计算当前容器下列表栏允许的最小与最大宽度边界（为详情栏保留最小可读空间）。 */
export function computeListPaneBounds(
  viewportWidth: number,
  mainWidth: number,
  fallbackDesiredWidth?: number | null
): { minWidth: number; maxWidth: number } {
  const minWidth = getMinListPaneWidth(viewportWidth);
  if (mainWidth <= 0) {
    const fallbackMax =
      fallbackDesiredWidth && fallbackDesiredWidth > minWidth
        ? Math.round(fallbackDesiredWidth)
        : minWidth;
    return { minWidth, maxWidth: fallbackMax };
  }
  const maxWidth = Math.max(minWidth, Math.floor(mainWidth - DETAIL_PANE_MIN_WIDTH));
  return { minWidth, maxWidth };
}

/** 将目标宽度约束在 [minWidth, maxWidth] 区间内。 */
export function clampListPaneWidth(
  desiredWidth: number | null,
  minWidth: number,
  maxWidth: number
): number {
  const target = desiredWidth === null ? minWidth : desiredWidth;
  return Math.round(Math.min(maxWidth, Math.max(minWidth, target)));
}

function loadSavedListPaneWidth(): number | null {
  if (typeof window === 'undefined') return null;
  try {
    const raw = window.localStorage.getItem(LIST_PANE_STORAGE_KEY);
    if (!raw) return null;
    const parsed = Number(raw);
    if (!Number.isFinite(parsed) || parsed <= 0) return null;
    return Math.round(parsed);
  } catch {
    return null;
  }
}

function persistListPaneWidth(width: number | null): void {
  if (typeof window === 'undefined') return;
  try {
    if (width === null) {
      window.localStorage.removeItem(LIST_PANE_STORAGE_KEY);
    } else {
      window.localStorage.setItem(LIST_PANE_STORAGE_KEY, String(Math.round(width)));
    }
  } catch {
    // 忽略受限存储环境异常
  }
}

function getCurrentViewportWidth(): number {
  return typeof window !== 'undefined' ? window.innerWidth : LIST_PANE_XL_BREAKPOINT;
}

/**
 * 管理邮件列表栏与详情栏之间的可拖拽分栏宽度：
 * - 以当前默认尺寸作为最小值（<1280px 为 356px，>=1280px 为 392px）；
 * - 拖拽过程直接同步 DOM 宽度避免大列表重渲染卡顿，松手后提交并持久化至 localStorage；
 * - 支持自动适配界面缩放（--aura-ui-zoom）与键盘方向键微调；窗口临时变窄时仅做视觉约束，不破坏已保存偏好。
 */
export function useListPaneWidth() {
  const mainRef = useRef<HTMLElement | null>(null);
  const listPaneRef = useRef<HTMLDivElement | null>(null);

  const [savedWidth, setSavedWidth] = useState<number | null>(() => loadSavedListPaneWidth());
  const [viewportWidth, setViewportWidth] = useState<number>(() => getCurrentViewportWidth());
  const [mainWidth, setMainWidth] = useState<number>(0);
  const [isResizing, setIsResizing] = useState(false);

  const draggingWidthRef = useRef<number | null>(null);
  const dragCleanupRef = useRef<(() => void) | null>(null);

  useLayoutEffect(() => {
    const updateMeasurements = () => {
      setViewportWidth(getCurrentViewportWidth());
      if (mainRef.current) {
        setMainWidth(mainRef.current.clientWidth);
      }
    };

    updateMeasurements();
    window.addEventListener('resize', updateMeasurements);

    let observer: ResizeObserver | null = null;
    if (typeof ResizeObserver !== 'undefined' && mainRef.current) {
      observer = new ResizeObserver(() => {
        updateMeasurements();
      });
      observer.observe(mainRef.current);
    }

    return () => {
      window.removeEventListener('resize', updateMeasurements);
      observer?.disconnect();
    };
  }, []);

  useEffect(() => {
    return () => {
      dragCleanupRef.current?.();
    };
  }, []);

  const { minWidth, maxWidth } = computeListPaneBounds(viewportWidth, mainWidth, savedWidth);
  const computedWidth = clampListPaneWidth(savedWidth, minWidth, maxWidth);
  const listWidth =
    isResizing && draggingWidthRef.current !== null ? draggingWidthRef.current : computedWidth;

  const handleResizeStart = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      if (e.button !== 0) return;
      e.preventDefault();

      dragCleanupRef.current?.();

      const handleEl = e.currentTarget;
      const pointerId = e.pointerId;
      try {
        handleEl.setPointerCapture?.(pointerId);
      } catch {
        // 忽略合成事件不支持指针捕获的场景
      }

      const listEl = listPaneRef.current;
      const rectWidth = listEl?.getBoundingClientRect().width ?? 0;
      const layoutWidth = listEl?.offsetWidth ?? 0;
      const rawZoom = layoutWidth > 0 && rectWidth > 0 ? rectWidth / layoutWidth : 1;
      const zoomScale = rawZoom >= 0.5 && rawZoom <= 3 ? rawZoom : 1;

      const startClientX = e.clientX;
      const startWidth = computedWidth;
      const currentMainWidth = mainRef.current?.clientWidth ?? mainWidth;
      const currentBounds = computeListPaneBounds(
        getCurrentViewportWidth(),
        currentMainWidth,
        savedWidth
      );

      let latestWidth = startWidth;
      let moved = false;
      draggingWidthRef.current = startWidth;

      const prevCursor = document.body.style.cursor;
      const prevUserSelect = document.body.style.userSelect;
      document.body.style.cursor = 'col-resize';
      document.body.style.userSelect = 'none';
      setIsResizing(true);

      const onPointerMove = (ev: PointerEvent) => {
        if (Math.abs(ev.clientX - startClientX) >= 1) {
          moved = true;
        }
        const deltaCss = (ev.clientX - startClientX) / zoomScale;
        const nextWidth = clampListPaneWidth(
          startWidth + deltaCss,
          currentBounds.minWidth,
          currentBounds.maxWidth
        );
        latestWidth = nextWidth;
        draggingWidthRef.current = nextWidth;
        if (listEl) {
          listEl.style.width = `${nextWidth}px`;
        }
        handleEl.setAttribute('aria-valuenow', String(nextWidth));
      };

      const finishDrag = () => {
        window.removeEventListener('pointermove', onPointerMove);
        window.removeEventListener('pointerup', finishDrag);
        window.removeEventListener('pointercancel', finishDrag);
        window.removeEventListener('blur', finishDrag);
        try {
          if (handleEl.hasPointerCapture?.(pointerId)) {
            handleEl.releasePointerCapture(pointerId);
          }
        } catch {
          // 忽略已释放的指针捕获
        }
        document.body.style.cursor = prevCursor;
        document.body.style.userSelect = prevUserSelect;
        draggingWidthRef.current = null;
        dragCleanupRef.current = null;
        setIsResizing(false);
        if (latestWidth !== startWidth || (moved && savedWidth !== null)) {
          setSavedWidth(latestWidth);
          persistListPaneWidth(latestWidth);
        }
      };

      dragCleanupRef.current = finishDrag;
      window.addEventListener('pointermove', onPointerMove);
      window.addEventListener('pointerup', finishDrag);
      window.addEventListener('pointercancel', finishDrag);
      window.addEventListener('blur', finishDrag);
    },
    [computedWidth, mainWidth, savedWidth]
  );

  const resetListWidth = useCallback(() => {
    setSavedWidth(null);
    persistListPaneWidth(null);
  }, []);

  const handleSeparatorKeyDown = useCallback(
    (e: React.KeyboardEvent<HTMLDivElement>) => {
      const step = e.shiftKey ? 40 : 16;
      if (e.key === 'ArrowLeft') {
        e.preventDefault();
        e.stopPropagation();
        const next = clampListPaneWidth(computedWidth - step, minWidth, maxWidth);
        setSavedWidth(next);
        persistListPaneWidth(next);
      } else if (e.key === 'ArrowRight') {
        e.preventDefault();
        e.stopPropagation();
        const next = clampListPaneWidth(computedWidth + step, minWidth, maxWidth);
        setSavedWidth(next);
        persistListPaneWidth(next);
      } else if (e.key === 'Home' || e.key === 'Enter') {
        e.preventDefault();
        e.stopPropagation();
        resetListWidth();
      }
    },
    [computedWidth, maxWidth, minWidth, resetListWidth]
  );

  return {
    mainRef,
    listPaneRef,
    listWidth,
    minWidth,
    maxWidth,
    isResizing,
    handleResizeStart,
    resetListWidth,
    handleSeparatorKeyDown,
  };
}
