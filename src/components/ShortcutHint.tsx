import React from 'react';
import { Z_LAYER } from './FloatingLayer';

interface ShortcutHintProps {
  keys: string;
  visible: boolean;
  /**
   * placement 控制提示徽标的定位方式，全部遵循零布局抖动原则：
   * - inline-right：覆盖在父容器右侧（适合侧边栏导航项、搜索框右侧）
   * - bottom-corner：贴在图标按钮下方浮出（适合顶部紧凑图标按钮）
   * - top-right：贴在按钮右上角浮出（适合带文字的胶囊按钮）
   */
  placement?: 'inline-right' | 'bottom-corner' | 'top-right';
  className?: string;
}

/**
 * 仅在长按 Command 键时柔和浮现的快捷键提示胶囊。
 * 始终使用 pointer-events-none 与绝对定位，严守 Zero Layout Shift 红线。
 */
export const ShortcutHint: React.FC<ShortcutHintProps> = ({
  keys,
  visible,
  placement = 'inline-right',
  className = '',
}) => {
  const posClass = {
    'inline-right': 'top-1/2 right-2 -translate-y-1/2',
    'bottom-corner': 'top-full left-1/2 mt-1 -translate-x-1/2',
    'top-right': '-top-2 -right-1.5',
  }[placement];

  return (
    <kbd
      aria-hidden="true"
      style={{ zIndex: Z_LAYER.inlineHint }}
      className={`pointer-events-none absolute inline-flex shrink-0 items-center justify-center rounded-md border border-zinc-900/15 bg-zinc-900/88 px-1.5 py-0.5 font-sans text-[10px] leading-none font-medium tracking-tight whitespace-nowrap text-white shadow-[0_4px_12px_rgba(15,23,42,0.22)] backdrop-blur-md transition-all duration-150 ${posClass} ${
        visible ? 'scale-100 opacity-100' : 'scale-95 opacity-0'
      } ${className}`}
    >
      {keys}
    </kbd>
  );
};
