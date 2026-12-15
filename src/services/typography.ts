import { useEffect, useState } from 'react';

export type UIFontPreset = 'system' | 'serif' | 'rounded' | 'custom';
export type UIScalePreset = 'compact' | 'standard' | 'comfortable' | 'large';
export type ReaderFontPreset = 'inherit' | 'system' | 'serif' | 'mono';
export type ReaderFontSize = 13 | 14 | 15 | 16 | 18;
export type ReaderLineHeight = 1.5 | 1.7 | 1.9;

export interface TypographySettings {
  uiFontPreset: UIFontPreset;
  customFontFamily: string;
  uiScale: UIScalePreset;
  readerFontPreset: ReaderFontPreset;
  readerFontSize: ReaderFontSize;
  readerLineHeight: ReaderLineHeight;
  enforceMinReaderFontSize: boolean;
}

export const DEFAULT_TYPOGRAPHY_SETTINGS: TypographySettings = {
  uiFontPreset: 'system',
  customFontFamily: '',
  uiScale: 'standard',
  readerFontPreset: 'inherit',
  readerFontSize: 15,
  readerLineHeight: 1.7,
  enforceMinReaderFontSize: false,
};

const STORAGE_KEY = 'aura-mail.typography.v1';
const CHANGE_EVENT = 'aura-mail:typography-changed';

export const SYSTEM_SANS_STACK =
  '-apple-system, BlinkMacSystemFont, "SF Pro Text", "SF Pro Display", "PingFang SC", "Hiragino Sans GB", "Helvetica Neue", sans-serif';

export const SERIF_STACK =
  '"New York", "Iowan Old Style", "Songti SC", "STSong", "PingFang SC", Georgia, serif';

export const ROUNDED_STACK =
  '"SF Pro Rounded", ui-rounded, -apple-system, "PingFang SC", "Hiragino Maru Gothic ProN", sans-serif';

export const MONO_STACK =
  '"SF Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, "PingFang SC", monospace';

export const UI_SCALE_ZOOM: Record<UIScalePreset, number> = {
  compact: 0.94,
  standard: 1,
  comfortable: 1.07,
  large: 1.14,
};

function sanitizeCustomFontName(raw: string): string {
  const cleaned = raw.replace(/[;"'<>\\]/g, '').trim();
  if (!cleaned) return '';
  // 允许用户输入逗号分隔的多字体，逐项安全包裹引号
  return cleaned
    .split(',')
    .map((part) => part.trim())
    .filter(Boolean)
    .map((part) => (/\s/.test(part) ? `"${part}"` : part))
    .join(', ');
}

export function resolveUIFontStack(settings: TypographySettings): string {
  switch (settings.uiFontPreset) {
    case 'serif':
      return SERIF_STACK;
    case 'rounded':
      return ROUNDED_STACK;
    case 'custom': {
      const custom = sanitizeCustomFontName(settings.customFontFamily);
      return custom ? `${custom}, ${SYSTEM_SANS_STACK}` : SYSTEM_SANS_STACK;
    }
    case 'system':
    default:
      return SYSTEM_SANS_STACK;
  }
}

export function resolveReaderFontStack(settings: TypographySettings): string {
  switch (settings.readerFontPreset) {
    case 'system':
      return SYSTEM_SANS_STACK;
    case 'serif':
      return SERIF_STACK;
    case 'mono':
      return MONO_STACK;
    case 'inherit':
    default:
      return resolveUIFontStack(settings);
  }
}

export function loadTypographySettings(): TypographySettings {
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY);
    if (!raw) return { ...DEFAULT_TYPOGRAPHY_SETTINGS };
    const parsed = JSON.parse(raw) as Partial<TypographySettings>;
    const validUiFonts: UIFontPreset[] = ['system', 'serif', 'rounded', 'custom'];
    const validScales: UIScalePreset[] = ['compact', 'standard', 'comfortable', 'large'];
    const validReaderFonts: ReaderFontPreset[] = ['inherit', 'system', 'serif', 'mono'];
    const validSizes: ReaderFontSize[] = [13, 14, 15, 16, 18];
    const validLineHeights: ReaderLineHeight[] = [1.5, 1.7, 1.9];

    return {
      uiFontPreset: validUiFonts.includes(parsed.uiFontPreset as UIFontPreset)
        ? (parsed.uiFontPreset as UIFontPreset)
        : DEFAULT_TYPOGRAPHY_SETTINGS.uiFontPreset,
      customFontFamily: typeof parsed.customFontFamily === 'string' ? parsed.customFontFamily : '',
      uiScale: validScales.includes(parsed.uiScale as UIScalePreset)
        ? (parsed.uiScale as UIScalePreset)
        : DEFAULT_TYPOGRAPHY_SETTINGS.uiScale,
      readerFontPreset: validReaderFonts.includes(parsed.readerFontPreset as ReaderFontPreset)
        ? (parsed.readerFontPreset as ReaderFontPreset)
        : DEFAULT_TYPOGRAPHY_SETTINGS.readerFontPreset,
      readerFontSize: validSizes.includes(parsed.readerFontSize as ReaderFontSize)
        ? (parsed.readerFontSize as ReaderFontSize)
        : DEFAULT_TYPOGRAPHY_SETTINGS.readerFontSize,
      readerLineHeight: validLineHeights.includes(parsed.readerLineHeight as ReaderLineHeight)
        ? (parsed.readerLineHeight as ReaderLineHeight)
        : DEFAULT_TYPOGRAPHY_SETTINGS.readerLineHeight,
      enforceMinReaderFontSize: Boolean(parsed.enforceMinReaderFontSize),
    };
  } catch {
    return { ...DEFAULT_TYPOGRAPHY_SETTINGS };
  }
}

export function applyTypographyToDocument(settings: TypographySettings): void {
  if (typeof document === 'undefined') return;
  const root = document.documentElement;
  const uiFont = resolveUIFontStack(settings);
  const readerFont = resolveReaderFontStack(settings);
  const zoom = UI_SCALE_ZOOM[settings.uiScale] ?? 1;

  root.style.setProperty('--aura-font-sans', uiFont);
  root.style.setProperty('--aura-font-mono', MONO_STACK);
  root.style.setProperty('--aura-font-serif', SERIF_STACK);
  root.style.setProperty('--font-sans', uiFont);
  root.style.setProperty('--font-mono', MONO_STACK);
  root.style.setProperty('--font-serif', SERIF_STACK);
  root.style.setProperty('--aura-ui-zoom', String(zoom));
  root.style.setProperty('--aura-reader-font', readerFont);
  root.style.setProperty('--aura-reader-size', `${settings.readerFontSize}px`);
  root.style.setProperty('--aura-reader-lh', String(settings.readerLineHeight));
}

export function saveTypographySettings(next: TypographySettings): TypographySettings {
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(next));
  } catch {
    // 忽略受限存储环境异常
  }
  applyTypographyToDocument(next);
  window.dispatchEvent(new CustomEvent<TypographySettings>(CHANGE_EVENT, { detail: next }));
  return next;
}

/** 订阅并更新全局排版偏好设置（跨组件即时生效）。 */
export function useTypographySettings(): [
  TypographySettings,
  (patch: Partial<TypographySettings>) => void,
  () => void,
] {
  const [settings, setSettings] = useState<TypographySettings>(() => loadTypographySettings());

  useEffect(() => {
    applyTypographyToDocument(settings);
  }, [settings]);

  useEffect(() => {
    const onChanged = (ev: Event) => {
      const detail = (ev as CustomEvent<TypographySettings>).detail;
      if (detail) {
        setSettings(detail);
      }
    };
    window.addEventListener(CHANGE_EVENT, onChanged);
    return () => window.removeEventListener(CHANGE_EVENT, onChanged);
  }, []);

  const updateSettings = (patch: Partial<TypographySettings>) => {
    const next = { ...loadTypographySettings(), ...patch };
    saveTypographySettings(next);
    setSettings(next);
  };

  const resetSettings = () => {
    const next = { ...DEFAULT_TYPOGRAPHY_SETTINGS };
    saveTypographySettings(next);
    setSettings(next);
  };

  return [settings, updateSettings, resetSettings];
}
