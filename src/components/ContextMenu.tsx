import React, { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { CLOSE_FLOATING_EVENT, Portal, Z_LAYER, getUiZoom } from './FloatingLayer';

export interface ContextMenuItem {
  /** 唯一标识；分隔线也需提供唯一 id */
  id: string;
  /** 分隔线项：仅渲染分隔线，其余字段忽略 */
  separator?: boolean;
  label?: string;
  icon?: React.ReactNode;
  /** 右侧快捷键/手势提示文案，如 "R"、"⌘↩" */
  shortcut?: string;
  disabled?: boolean;
  /** 危险操作（删除等）使用玫瑰色强调 */
  danger?: boolean;
  onSelect?: () => void | Promise<void>;
}

export interface ContextMenuPosition {
  x: number;
  y: number;
}

interface ContextMenuProps {
  /** 菜单左上角视口坐标；为 null 时不渲染 */
  position: ContextMenuPosition | null;
  items: ContextMenuItem[];
  onClose: () => void;
  /** 最小宽度（px），默认 196 */
  minWidth?: number;
  ariaLabel?: string;
}

const VIEWPORT_MARGIN = 8;

/**
 * 全站统一右键菜单组件（macOS Liquid Glass 风格）：
 * - 通过 Portal 挂到顶层浮层容器，脱离祖先层叠上下文与 overflow 裁剪；
 * - 统一支持图标、分隔线、禁用态、快捷键提示、危险操作强调；
 * - 按菜单实际尺寸钳制在视口内；支持 Esc / 点击外部 / 滚动 / 窗口失焦关闭，
 *   以及 ↑/↓ 移动高亮、Enter/Space 触发当前项。
 */
export const ContextMenu: React.FC<ContextMenuProps> = ({
  position,
  items,
  onClose,
  minWidth = 196,
  ariaLabel = '上下文菜单',
}) => {
  const open = position !== null;
  const [coords, setCoords] = useState<{ left: number; top: number } | null>(null);
  const [activeIndex, setActiveIndex] = useState(-1);
  const activeIndexRef = useRef(-1);
  activeIndexRef.current = activeIndex;
  const menuRef = useRef<HTMLDivElement | null>(null);
  const itemsRef = useRef(items);
  itemsRef.current = items;

  useEffect(() => {
    if (!open) {
      setCoords(null);
      setActiveIndex(-1);
      return;
    }
    setActiveIndex(-1);
  }, [open, position?.x, position?.y]);

  // 布局阶段按菜单实际尺寸钳制到视口内，避免贴边溢出。
  // #aura-floating-root 继承 #root 的 CSS zoom：position 为视口像素，先除以 zoom 换算到局部坐标系，
  // 菜单实测 offsetWidth/offsetHeight 与视口可用空间也按同一局部坐标系比较。
  useLayoutEffect(() => {
    if (!position) return;
    const zoom = getUiZoom();
    const el = menuRef.current;
    const width = el?.offsetWidth ?? minWidth;
    const height = el?.offsetHeight ?? 0;
    const viewportWidth = window.innerWidth / zoom;
    const viewportHeight = window.innerHeight / zoom;
    const maxLeft = Math.max(VIEWPORT_MARGIN, viewportWidth - width - VIEWPORT_MARGIN);
    const maxTop = Math.max(VIEWPORT_MARGIN, viewportHeight - height - VIEWPORT_MARGIN);
    const left = Math.min(Math.max(position.x / zoom, VIEWPORT_MARGIN), maxLeft);
    const top = Math.min(Math.max(position.y / zoom, VIEWPORT_MARGIN), maxTop);
    setCoords((prev) => (prev && prev.left === left && prev.top === top ? prev : { left, top }));
    el?.focus({ preventScroll: true });
  }, [position, minWidth, items.length]);

  const activate = useCallback(
    (item: ContextMenuItem) => {
      if (item.separator || item.disabled) return;
      onClose();
      void item.onSelect?.();
    },
    [onClose]
  );

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (e: PointerEvent) => {
      if (menuRef.current?.contains(e.target as Node)) return;
      onClose();
    };
    const onKeyDown = (e: KeyboardEvent) => {
      // 放行带 ⌘/Ctrl/Alt 的系统或应用组合键（⌘Q/⌘W/⌘P 等），不做一律吞掉
      if ((e.metaKey || e.ctrlKey || e.altKey) && e.key !== 'Escape') return;
      const handledKey =
        e.key === 'Escape' ||
        e.key === 'ArrowDown' ||
        e.key === 'ArrowUp' ||
        e.key === 'Enter' ||
        e.key === ' ';
      if (handledKey) {
        e.preventDefault();
        // 阻断同在 window 监听的后注册处理器（如全局单键快捷键），同时避免误触发应用操作
        e.stopImmediatePropagation();
        if (e.key === 'Escape') {
          onClose();
          return;
        }
        const list = itemsRef.current;
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
          if (list.length === 0) return;
          setActiveIndex((prev) => {
            const step = e.key === 'ArrowDown' ? 1 : -1;
            // 首次 ArrowUp 从末尾开始，直接落到最后一项，而不是跳过它
            let next = prev < 0 && step < 0 ? list.length : prev;
            for (let i = 0; i < list.length; i++) {
              next = (next + step + list.length) % list.length;
              const candidate = list[next];
              if (candidate && !candidate.separator && !candidate.disabled) return next;
            }
            return prev;
          });
          return;
        }
        const current = activeIndexRef.current;
        if (current >= 0) {
          const item = list[current];
          if (item && !item.separator && !item.disabled) activate(item);
        }
        return;
      }
      // 菜单打开期间吞掉无修饰符的单键快捷键（J/K/E/S/R 等），放行带 ⌘/Ctrl/Alt 的系统组合键
      if (!e.metaKey && !e.ctrlKey && !e.altKey) {
        e.stopImmediatePropagation();
      }
    };
    const onScroll = (e: Event) => {
      if (menuRef.current?.contains(e.target as Node)) return;
      onClose();
    };
    const close = () => onClose();
    window.addEventListener('pointerdown', onPointerDown, true);
    window.addEventListener('keydown', onKeyDown, true);
    window.addEventListener('scroll', onScroll, true);
    window.addEventListener('resize', close);
    window.addEventListener('blur', close);
    window.addEventListener(CLOSE_FLOATING_EVENT, close);
    return () => {
      window.removeEventListener('pointerdown', onPointerDown, true);
      window.removeEventListener('keydown', onKeyDown, true);
      window.removeEventListener('scroll', onScroll, true);
      window.removeEventListener('resize', close);
      window.removeEventListener('blur', close);
      window.removeEventListener(CLOSE_FLOATING_EVENT, close);
    };
  }, [open, activate, onClose]);

  if (!position) return null;

  return (
    <Portal>
      <div
        ref={menuRef}
        role="menu"
        aria-label={ariaLabel}
        tabIndex={-1}
        style={{
          position: 'fixed',
          left: coords?.left ?? position.x / getUiZoom(),
          top: coords?.top ?? position.y / getUiZoom(),
          minWidth,
          maxHeight: Math.max(80, window.innerHeight / getUiZoom() - VIEWPORT_MARGIN * 2),
          zIndex: Z_LAYER.contextMenu,
        }}
        onClick={(e) => e.stopPropagation()}
        onContextMenu={(e) => {
          e.preventDefault();
          e.stopPropagation();
        }}
        className="glass-capsule overflow-y-auto rounded-xl border border-black/[0.08] p-1 text-[12.5px] text-zinc-800 shadow-lg outline-none"
      >
        {items.map((item, idx) =>
          item.separator ? (
            <div
              key={item.id}
              role="separator"
              className="my-1 border-t border-black/[0.06]"
            />
          ) : (
            <button
              key={item.id}
              type="button"
              role="menuitem"
              disabled={item.disabled}
              onMouseEnter={() => {
                if (!item.disabled) setActiveIndex(idx);
              }}
              onClick={() => activate(item)}
              className={`flex w-full items-center gap-2 rounded-lg px-2.5 py-1.5 text-left transition ${
                item.disabled
                  ? 'cursor-default text-zinc-400 opacity-50'
                  : item.danger
                    ? activeIndex === idx
                      ? 'bg-rose-50 text-rose-700'
                      : 'text-rose-600 hover:bg-rose-50'
                    : activeIndex === idx
                      ? 'bg-black/[0.06]'
                      : 'hover:bg-black/[0.05]'
              }`}
            >
              <span
                className={`flex h-3.5 w-3.5 shrink-0 items-center justify-center ${
                  item.danger ? '' : 'text-zinc-500'
                }`}
              >
                {item.icon}
              </span>
              <span className="min-w-0 flex-1 truncate">{item.label}</span>
              {item.shortcut && (
                <span className="shrink-0 text-[10.5px] font-normal tabular-nums text-zinc-400">
                  {item.shortcut}
                </span>
              )}
            </button>
          )
        )}
      </div>
    </Portal>
  );
};
