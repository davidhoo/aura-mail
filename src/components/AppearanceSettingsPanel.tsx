import React from 'react';
import { RotateCcw, Sparkles, Type } from 'lucide-react';
import {
  ReaderFontPreset,
  ReaderFontSize,
  ReaderLineHeight,
  resolveReaderFontStack,
  resolveUIFontStack,
  ROUNDED_STACK,
  SERIF_STACK,
  SYSTEM_SANS_STACK,
  UIFontPreset,
  UIScalePreset,
  useTypographySettings,
} from '../services/typography';

interface AppearanceSettingsPanelProps {
  onToast?: (msg: string) => void;
}

const UI_FONT_OPTIONS: {
  id: UIFontPreset;
  name: string;
  desc: string;
  sample: string;
  previewFont: string;
}[] = [
  {
    id: 'system',
    name: '系统原生',
    desc: 'SF Pro + 苹方（Apple 原生通透感）',
    sample: 'Aura 邮件 Aa 12:30',
    previewFont: SYSTEM_SANS_STACK,
  },
  {
    id: 'serif',
    name: '清雅衬线',
    desc: 'New York + 宋体，更具书卷阅读感',
    sample: 'Aura 邮件 Aa 12:30',
    previewFont: SERIF_STACK,
  },
  {
    id: 'rounded',
    name: '圆润柔和',
    desc: 'SF Pro Rounded + 苹方，温和轻快',
    sample: 'Aura 邮件 Aa 12:30',
    previewFont: ROUNDED_STACK,
  },
  {
    id: 'custom',
    name: '自定义本机字体',
    desc: '指定 macOS 已安装的字体名（离线）',
    sample: '自定义字形 Aa 12:30',
    previewFont: SYSTEM_SANS_STACK,
  },
];

const UI_SCALE_OPTIONS: { id: UIScalePreset; label: string; sub: string }[] = [
  { id: 'compact', label: '紧凑', sub: '94%' },
  { id: 'standard', label: '标准', sub: '100%' },
  { id: 'comfortable', label: '舒适', sub: '107%' },
  { id: 'large', label: '大号', sub: '114%' },
];

const READER_FONT_OPTIONS: { id: ReaderFontPreset; label: string }[] = [
  { id: 'inherit', label: '跟随界面' },
  { id: 'system', label: '无衬线' },
  { id: 'serif', label: '衬线阅读' },
  { id: 'mono', label: '等宽技术' },
];

const READER_SIZE_OPTIONS: ReaderFontSize[] = [13, 14, 15, 16, 18];

const READER_LH_OPTIONS: { value: ReaderLineHeight; label: string }[] = [
  { value: 1.5, label: '紧凑 1.5' },
  { value: 1.7, label: '标准 1.7' },
  { value: 1.9, label: '宽松 1.9' },
];

const POPULAR_LOCAL_FONTS = ['LXGW WenKai', 'Inter', 'MiSans', 'HarmonyOS Sans SC', 'PingFang SC'];

export const AppearanceSettingsPanel: React.FC<AppearanceSettingsPanelProps> = ({ onToast }) => {
  const [settings, updateSettings, resetSettings] = useTypographySettings();

  const uiPreviewStack = resolveUIFontStack(settings);
  const readerPreviewStack = resolveReaderFontStack(settings);

  return (
    <div className="space-y-4">
      {/* 实时排版预览卡 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/90 p-4 shadow-2xs">
        <div className="mb-3 flex items-center justify-between gap-2">
          <div className="flex items-center gap-1.5 text-[12px] font-semibold text-zinc-800">
            <Type className="h-3.5 w-3.5 text-blue-600" />
            <span>实时排版预览</span>
          </div>
          <button
            type="button"
            onClick={() => {
              resetSettings();
              onToast?.('已恢复默认外观与字体设置');
            }}
            className="inline-flex items-center gap-1 rounded-lg border border-black/[0.07] bg-white px-2.5 py-1 text-[11.5px] font-medium text-zinc-600 transition hover:bg-zinc-50 hover:text-zinc-900"
          >
            <RotateCcw className="h-3 w-3" />
            <span>恢复默认</span>
          </button>
        </div>

        <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
          {/* 模拟列表卡片预览 */}
          <div
            style={{ fontFamily: uiPreviewStack }}
            className="rounded-xl border border-black/[0.06] bg-zinc-50/70 p-3"
          >
            <div className="mb-1 flex items-center justify-between text-[11px] text-zinc-400">
              <span>列表项样式</span>
              <span className="tabular-nums">14:32</span>
            </div>
            <div className="flex items-center gap-1.5">
              <span className="text-[13px] font-semibold text-zinc-900">林致远</span>
              <span className="inline-flex items-center gap-0.5 rounded-full bg-blue-500/12 px-1.5 py-0.2 text-[10px] font-medium text-blue-700">
                <Sparkles className="h-2.5 w-2.5" />
                待答复
              </span>
            </div>
            <p className="mt-0.5 truncate text-[12.5px] font-medium text-zinc-800">
              关于 Q4 前端架构与设计系统升级评审
            </p>
            <p className="mt-0.5 line-clamp-1 text-[11.5px] text-zinc-500">
              Hi Alex，附件是本周更新的方案，麻烦今天下班前确认一下排期与资源。
            </p>
          </div>

          {/* 模拟邮件正文预览 */}
          <div
            style={{
              fontFamily: readerPreviewStack,
              fontSize: `${settings.readerFontSize}px`,
              lineHeight: settings.readerLineHeight,
            }}
            className="rounded-xl border border-black/[0.06] bg-white p-3 text-zinc-800"
          >
            <div className="mb-1 font-sans text-[10.5px] text-zinc-400">
              邮件正文（{settings.readerFontSize}px · 行距 {settings.readerLineHeight}）
            </div>
            <p className="m-0">
              你好，Aura Mail 正文排版已针对中英文混排（CJK + Latin）与高分屏清晰度优化，支持按阅读习惯实时调节字号与行距。
            </p>
          </div>
        </div>
      </div>

      {/* 界面字体风格 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/90 p-4">
        <div className="mb-2.5">
          <div className="text-[13px] font-semibold text-zinc-900">界面字体风格</div>
          <p className="text-[11.5px] text-zinc-500">
            应用于侧边栏、邮件列表、信头与导航控件，纯本地系统字库加载，零网络请求。
          </p>
        </div>
        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
          {UI_FONT_OPTIONS.map((opt) => {
            const active = settings.uiFontPreset === opt.id;
            return (
              <button
                key={opt.id}
                type="button"
                onClick={() => updateSettings({ uiFontPreset: opt.id })}
                className={`rounded-xl border p-3 text-left transition ${
                  active
                    ? 'border-blue-500/40 bg-blue-50/55 ring-1 ring-blue-500/20'
                    : 'border-black/[0.06] bg-white hover:border-black/[0.12] hover:bg-zinc-50/60'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="text-[12.5px] font-semibold text-zinc-900">{opt.name}</span>
                  <span
                    style={{ fontFamily: opt.previewFont }}
                    className="text-[11.5px] text-zinc-500"
                  >
                    {opt.sample}
                  </span>
                </div>
                <p className="mt-1 text-[11px] text-zinc-500">{opt.desc}</p>
              </button>
            );
          })}
        </div>

        {settings.uiFontPreset === 'custom' && (
          <div className="mt-3 rounded-xl border border-black/[0.06] bg-zinc-50/70 p-3">
            <label className="mb-1.5 block text-[11.5px] font-medium text-zinc-700">
              本机已安装字体名称（可用英文逗号分隔备选）
            </label>
            <input
              type="text"
              value={settings.customFontFamily}
              onChange={(e) => updateSettings({ customFontFamily: e.target.value })}
              placeholder="例如：LXGW WenKai, Inter, PingFang SC"
              className="w-full rounded-lg border border-black/[0.08] bg-white px-2.5 py-1.5 text-[12.5px] text-zinc-900 placeholder:text-zinc-400 focus:border-blue-500/40 focus:outline-none"
            />
            <div className="mt-2 flex flex-wrap items-center gap-1.5">
              <span className="text-[10.5px] text-zinc-400">常用填入：</span>
              {POPULAR_LOCAL_FONTS.map((f) => (
                <button
                  key={f}
                  type="button"
                  onClick={() => updateSettings({ customFontFamily: f })}
                  className="rounded-md border border-black/[0.06] bg-white px-2 py-0.5 text-[11px] text-zinc-600 transition hover:border-blue-500/30 hover:text-blue-700"
                >
                  {f}
                </button>
              ))}
            </div>
          </div>
        )}
      </div>

      {/* 界面字号缩放 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/90 p-4">
        <div className="mb-2.5 flex items-center justify-between gap-2">
          <div>
            <div className="text-[13px] font-semibold text-zinc-900">界面字号与缩放</div>
            <p className="text-[11.5px] text-zinc-500">
              整体调整侧边栏、邮件列表与控件尺寸，外接 4K/5K 屏推荐「舒适」或「大号」。
            </p>
          </div>
        </div>
        <div className="grid grid-cols-4 gap-2">
          {UI_SCALE_OPTIONS.map((opt) => {
            const active = settings.uiScale === opt.id;
            return (
              <button
                key={opt.id}
                type="button"
                onClick={() => updateSettings({ uiScale: opt.id })}
                className={`rounded-xl border px-3 py-2 text-center transition ${
                  active
                    ? 'border-blue-500/40 bg-blue-50/60 font-semibold text-blue-700 ring-1 ring-blue-500/20'
                    : 'border-black/[0.06] bg-white text-zinc-700 hover:bg-zinc-50'
                }`}
              >
                <div className="text-[12.5px]">{opt.label}</div>
                <div className="text-[10.5px] tabular-nums opacity-70">{opt.sub}</div>
              </button>
            );
          })}
        </div>
      </div>

      {/* 邮件正文阅读排版 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/90 p-4 space-y-3.5">
        <div>
          <div className="text-[13px] font-semibold text-zinc-900">邮件正文与撰写排版</div>
          <p className="text-[11.5px] text-zinc-500">
            独立控制邮件阅读器、纯文本视图、打印预览与写信编辑器的默认排版。
          </p>
        </div>

        {/* 正文字体 */}
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-[12px] font-medium text-zinc-700">正文阅读字体</span>
          <div className="inline-flex rounded-xl bg-black/[0.04] p-0.5">
            {READER_FONT_OPTIONS.map((opt) => {
              const active = settings.readerFontPreset === opt.id;
              return (
                <button
                  key={opt.id}
                  type="button"
                  onClick={() => updateSettings({ readerFontPreset: opt.id })}
                  className={`rounded-lg px-2.5 py-1 text-[11.5px] font-medium transition ${
                    active ? 'bg-white text-zinc-900 shadow-2xs' : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  {opt.label}
                </button>
              );
            })}
          </div>
        </div>

        {/* 正文字号 */}
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-[12px] font-medium text-zinc-700">正文默认字号</span>
          <div className="inline-flex rounded-xl bg-black/[0.04] p-0.5">
            {READER_SIZE_OPTIONS.map((sz) => {
              const active = settings.readerFontSize === sz;
              return (
                <button
                  key={sz}
                  type="button"
                  onClick={() => updateSettings({ readerFontSize: sz })}
                  className={`rounded-lg px-2.5 py-1 text-[11.5px] font-medium tabular-nums transition ${
                    active ? 'bg-white text-zinc-900 shadow-2xs' : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  {sz}px
                </button>
              );
            })}
          </div>
        </div>

        {/* 正文行距 */}
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-[12px] font-medium text-zinc-700">正文行距</span>
          <div className="inline-flex rounded-xl bg-black/[0.04] p-0.5">
            {READER_LH_OPTIONS.map((lh) => {
              const active = settings.readerLineHeight === lh.value;
              return (
                <button
                  key={lh.value}
                  type="button"
                  onClick={() => updateSettings({ readerLineHeight: lh.value })}
                  className={`rounded-lg px-2.5 py-1 text-[11.5px] font-medium tabular-nums transition ${
                    active ? 'bg-white text-zinc-900 shadow-2xs' : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  {lh.label}
                </button>
              );
            })}
          </div>
        </div>

        {/* 防超小字号开关 */}
        <div className="flex items-center justify-between gap-4 border-t border-black/[0.05] pt-3">
          <div>
            <div className="text-[12px] font-medium text-zinc-800">统一正文可读字号（防超小字体）</div>
            <p className="text-[11px] text-zinc-500">
              开启后将邮件 HTML 中自带的超小段落文字统一拉齐至上述字号与行距，适合阅读旧系统发的窄小通知邮件。
            </p>
          </div>
          <button
            type="button"
            role="switch"
            aria-checked={settings.enforceMinReaderFontSize}
            onClick={() =>
              updateSettings({ enforceMinReaderFontSize: !settings.enforceMinReaderFontSize })
            }
            className={`relative h-5 w-9 shrink-0 rounded-full transition ${
              settings.enforceMinReaderFontSize ? 'bg-blue-600' : 'bg-zinc-300'
            }`}
          >
            <span
              className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition-transform ${
                settings.enforceMinReaderFontSize ? 'translate-x-4' : 'translate-x-0'
              }`}
            />
          </button>
        </div>
      </div>
    </div>
  );
};
