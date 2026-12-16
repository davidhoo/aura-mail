import React, { useEffect, useState } from 'react';
import { createPortal } from 'react-dom';

/**
 * 全站浮层层级表（数值越大越靠上）。所有独立浮层统一通过 Portal 挂到 #root 下的
 * 顶层挂载点，不再使用局部 z-40/z-50，避免与侧栏 / 主内容区各自的层叠上下文混比而被遮挡或裁剪。
 *
 * 层级（高 → 低）：
 *   toast(1400) > contextMenu(1300) > dropdown/popover(1250) > modal(1200)
 *   > 应用级提示条(1000) > 行内局部小提示(200)
 * - dropdown/popover 必须高于 modal：收件人自动补全建议等会出现在撰写窗口等模态框内；
 * - contextMenu 高于普通下拉/popover；
 * - toast 高于全部：即使模态框打开，操作反馈也必须可见。
 */
export const Z_LAYER = {
  /** 行内局部悬浮控件（正文查找条、快捷键小提示等，随所在容器层叠上下文） */
  inlineHint: 200,
  /** 应用级悬浮提示条（长按 Command 的快捷键总览） */
  hintBar: 1000,
  /** 模态框（遮罩 + 面板） */
  modal: 1200,
  /** 下拉菜单 / 自动补全建议 / 轻量 popover（允许出现在模态框内） */
  dropdown: 1250,
  /** 右键上下文菜单 */
  contextMenu: 1300,
  /** Toast 轻提示 */
  toast: 1400,
} as const;

/** App 根容器最后渲染的统一浮层挂载节点 id（见 App.tsx）。 */
export const FLOATING_HOST_ID = 'aura-floating-root';

/**
 * 获取统一浮层挂载点：App 根容器（.aura-app-shell）内与侧栏 / 主内容区同级的空节点。
 * 浮层挂在这里既脱离侧栏 glass-sidebar（backdrop-filter）、列表滚动容器、主内容区（overflow-hidden 等）
 * 祖先创建的层叠上下文与裁剪，又继续继承 #root 上的 --aura-ui-zoom 缩放与字体变量。
 */
export function getFloatingHost(): HTMLElement | null {
  if (typeof document === 'undefined') return null;
  return document.getElementById(FLOATING_HOST_ID);
}

/** 统一关闭浮层事件名：由正文 iframe 桥接或显式调用触发，各浮层监听后自行关闭。 */
export const CLOSE_FLOATING_EVENT = 'aura:close-floating';

/** 请求关闭当前所有已打开的独立浮层（右键菜单、下拉建议、popover 等），保证同一时刻最多只保留一个。 */
export function closeAllFloatingLayers(): void {
  if (typeof window === 'undefined') return;
  window.dispatchEvent(new CustomEvent(CLOSE_FLOATING_EVENT));
}

/**
 * 读取界面缩放系数（#root 上应用的 --aura-ui-zoom，默认 1）。
 * #aura-floating-root 位于 #root 内部并继承该 CSS zoom，而指针事件坐标、getBoundingClientRect
 * 与 window.innerWidth/innerHeight 都是未缩放的视口像素；因此浮层定位前需统一除以该系数换算回
 * #root 局部坐标系，否则缩放 ≠ 100% 时菜单/下拉会整体偏移并钳制错误。
 */
export function getUiZoom(): number {
  if (typeof document === 'undefined') return 1;
  try {
    const raw = getComputedStyle(document.documentElement)
      .getPropertyValue('--aura-ui-zoom')
      .trim();
    const zoom = Number.parseFloat(raw);
    if (Number.isFinite(zoom) && zoom > 0) return zoom;
  } catch {
    // 忽略读取异常，回退到 100%
  }
  return 1;
}

/**
 * 统一浮层 Portal：模态框、右键菜单、自动补全建议、popover、toast 等均应包裹在此组件内。
 * 挂载节点随 App 首次提交一起进入 DOM，因此首帧首次渲染的 Portal（如底部快捷键总览）会在
 * 挂载后的 effect 中拿到宿主再渲染；交互触发的浮层（菜单/下拉/模态框）渲染时宿主已存在，无额外延迟。
 */
export const Portal: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const [host, setHost] = useState<HTMLElement | null>(() => getFloatingHost());
  useEffect(() => {
    if (!host) setHost(getFloatingHost());
  }, [host]);
  if (!host) return null;
  return createPortal(children, host);
};

export interface AnchoredLayerOptions {
  /** 固定宽度（#root 局部 CSS px）；不传时跟随锚点宽度 */
  width?: number;
  /** 与锚点间距（局部 CSS px） */
  offset?: number;
  /** 期望最大高度（局部 CSS px，实际还会受视口可用空间约束） */
  maxHeight?: number;
  /** 水平对齐：start 左对齐锚点左边，end 右对齐锚点右边 */
  align?: 'start' | 'end';
  /** 界面缩放系数（--aura-ui-zoom）；传入的 anchor / viewport 为视口像素，内部会除以该系数 */
  zoom?: number;
}

export interface AnchoredLayerRect {
  left: number;
  top?: number;
  bottom?: number;
  width: number;
  maxHeight: number;
}

/**
 * 按锚点矩形计算 fixed 浮层的位置（默认在锚点下方展开，空间不足时翻到上方），并钳制在视口内。
 * 纯函数，便于推理与复用。
 */
export function computeAnchoredLayerRect(
  anchor: { left: number; right: number; top: number; bottom: number; width: number },
  options: AnchoredLayerOptions = {},
  viewport: { width: number; height: number } =
    typeof window !== 'undefined'
      ? { width: window.innerWidth, height: window.innerHeight }
      : { width: 1440, height: 900 }
): AnchoredLayerRect {
  const zoom = Number.isFinite(options.zoom) && (options.zoom ?? 0) > 0 ? options.zoom! : 1;
  // 入参均为未缩放的视口像素，先换算到 #root 局部坐标系（fixed 的 left/top/width 会再乘以 zoom 渲染）
  const localAnchor = {
    left: anchor.left / zoom,
    right: anchor.right / zoom,
    top: anchor.top / zoom,
    bottom: anchor.bottom / zoom,
    width: anchor.width / zoom,
  };
  const localViewport = { width: viewport.width / zoom, height: viewport.height / zoom };

  const offset = options.offset ?? 4;
  const maxHeight = options.maxHeight ?? 320;
  const margin = 8;
  const rawWidth = options.width ?? localAnchor.width;
  const width = Math.max(120, Math.min(rawWidth, localViewport.width - margin * 2));
  let left = options.align === 'end' ? localAnchor.right - width : localAnchor.left;
  left = Math.max(margin, Math.min(left, localViewport.width - width - margin));

  const spaceBelow = localViewport.height - localAnchor.bottom - offset - margin;
  const spaceAbove = localAnchor.top - offset - margin;
  const openUp = spaceBelow < Math.min(maxHeight, 160) && spaceAbove > spaceBelow;
  if (openUp) {
    return {
      left,
      bottom: localViewport.height - localAnchor.top + offset,
      width,
      maxHeight: Math.max(80, Math.min(maxHeight, spaceAbove)),
    };
  }
  return {
    left,
    top: localAnchor.bottom + offset,
    width,
    maxHeight: Math.max(80, Math.min(maxHeight, spaceBelow)),
  };
}

/**
 * 订阅锚点位置变化（窗口缩放 / 任意容器滚动），返回可直接用于 fixed 浮层的定位样式。
 * open 为 false 时返回 null，调用方未拿到样式前不渲染浮层。
 */
export function useAnchoredLayerStyle<T extends HTMLElement>(
  open: boolean,
  anchorRef: React.RefObject<T | null>,
  options: AnchoredLayerOptions = {}
): React.CSSProperties | null {
  const { width, offset, maxHeight, align } = options;
  const [style, setStyle] = useState<React.CSSProperties | null>(null);

  useEffect(() => {
    if (!open) {
      setStyle(null);
      return;
    }
    const update = () => {
      const el = anchorRef.current;
      if (!el) return;
      const rect = el.getBoundingClientRect();
      const pos = computeAnchoredLayerRect(
        { left: rect.left, right: rect.right, top: rect.top, bottom: rect.bottom, width: rect.width },
        { width, offset, maxHeight, align, zoom: getUiZoom() }
      );
      setStyle({
        position: 'fixed',
        left: pos.left,
        top: pos.top,
        bottom: pos.bottom,
        width: pos.width,
        maxHeight: pos.maxHeight,
        zIndex: Z_LAYER.dropdown,
      });
    };
    update();
    window.addEventListener('resize', update);
    window.addEventListener('scroll', update, true);
    return () => {
      window.removeEventListener('resize', update);
      window.removeEventListener('scroll', update, true);
    };
  }, [open, anchorRef, width, offset, maxHeight, align]);

  return style;
}
