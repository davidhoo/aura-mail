import React, { useEffect, useState } from 'react';
import {
  Activity,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Cpu,
  HelpCircle,
  Loader2,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
} from 'lucide-react';
import {
  AIConfig,
  AIDecisionPreset,
  AITestResult,
  AIUnavailableState,
  DEFAULT_DECISION_PRESETS,
  mailClient,
} from '../services/mailClient';
import { AIUnavailableHint } from './AIUnavailableHint';

interface AISettingsPanelProps {
  onToast: (msg: string) => void;
}

interface LLMPreset {
  id: string;
  label: string;
  endpoint: string;
  model: string;
  intranetOnly: boolean;
  hint: string;
}

const LLM_PRESETS: LLMPreset[] = [
  {
    id: 'ollama',
    label: '本机 Ollama',
    endpoint: 'http://127.0.0.1:11434/v1/chat/completions',
    model: 'qwen2.5:14b',
    intranetOnly: true,
    hint: '适合本机离线运行，无需 API Key，数据不出电脑',
  },
  {
    id: 'lmstudio',
    label: '本机 LM Studio',
    endpoint: 'http://127.0.0.1:1234/v1/chat/completions',
    model: 'deepseek-r1-distill-qwen-14b',
    intranetOnly: true,
    hint: '启动 LM Studio 本地服务后即可直连，无需 API Key',
  },
  {
    id: 'deepseek',
    label: 'DeepSeek 官方',
    endpoint: 'https://api.deepseek.com/v1/chat/completions',
    model: 'deepseek-chat',
    intranetOnly: false,
    hint: '云端服务：已自动关闭「仅限本机与内网」，请填写你的 API Key',
  },
  {
    id: 'intranet',
    label: '企业内网网关',
    endpoint: 'https://ai.corp.example/v1/chat/completions',
    model: 'deepseek-chat',
    intranetOnly: true,
    hint: '连接公司内网 OpenAI 兼容网关，已保持「仅限本机与内网」开启',
  },
];

// 仅用于前端展示提示与预设联动；真正的内网硬隔离始终由后端 validateAIEndpointGuardrail 执行。
function isPrivateIPv4(host: string): boolean {
  const parts = host.split('.');
  if (parts.length !== 4) return false;
  const nums = parts.map((p) => (/^\d{1,3}$/.test(p) ? Number(p) : NaN));
  if (nums.some((n) => !Number.isInteger(n) || n < 0 || n > 255)) return false;
  const [a, b] = nums;
  return (
    a === 127 ||
    a === 10 ||
    (a === 172 && b >= 16 && b <= 31) ||
    (a === 192 && b === 168) ||
    (a === 169 && b === 254)
  );
}

function isLikelyLocalOrPrivateEndpoint(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed) return true;
  try {
    const u = new URL(trimmed);
    const h = u.hostname.toLowerCase().replace(/^\[|\]$/g, '');
    if (!h) return false;
    if (h === 'localhost' || h === '::1') return true;
    if (isPrivateIPv4(h)) return true;
    // IPv4-mapped IPv6（点分十进制与 WHATWG URL 规范化后的十六进制 ::ffff:7f00:1）
    const mapped = h.match(/^::ffff:(\d{1,3}(?:\.\d{1,3}){3})$/);
    if (mapped && isPrivateIPv4(mapped[1])) return true;
    const mappedHex = h.match(/^::ffff:([0-9a-f]{1,4}):([0-9a-f]{1,4})$/);
    if (mappedHex) {
      const hi = parseInt(mappedHex[1], 16);
      const lo = parseInt(mappedHex[2], 16);
      const ipv4 = `${(hi >> 8) & 0xff}.${hi & 0xff}.${(lo >> 8) & 0xff}.${lo & 0xff}`;
      if (isPrivateIPv4(ipv4)) return true;
    }
    // IPv6 ULA（fc00::/7）与链路本地（fe80::/10）
    if (h.includes(':') && (/^f[cd][0-9a-f]{2}:/.test(h) || /^fe[89ab][0-9a-f]:/.test(h))) return true;
    // 无点号单标签内网主机名（排除公网 IPv6），以及常见的本机/内网后缀
    if ((!h.includes('.') && !h.includes(':')) || h.endsWith('.local') || h.endsWith('.internal') || h.endsWith('.corp')) {
      return true;
    }
    return false;
  } catch {
    return false;
  }
}

export const AISettingsPanel: React.FC<AISettingsPanelProps> = ({ onToast }) => {
  const [cfg, setCfg] = useState<AIConfig | null>(null);
  const [decisionApiKey, setDecisionApiKey] = useState('');
  const [llmApiKey, setLlmApiKey] = useState('');
  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState<'decision' | 'llm' | null>(null);
  const [testResults, setTestResults] = useState<Record<string, AITestResult>>({});
  const [errorMsg, setErrorMsg] = useState<string | null>(null);
  const [presetHint, setPresetHint] = useState<string | null>(null);
  const [decisionPresetHint, setDecisionPresetHint] = useState<string | null>(null);
  const [classifierExpanded, setClassifierExpanded] = useState(false);
  const [decisionCustomExpanded, setDecisionCustomExpanded] = useState(false);
  const [advancedExpanded, setAdvancedExpanded] = useState(false);
  // AI 服务熔断状态：设置页给出中性提示 + 手动重试，而不是把连接失败渲染成配置错误
  const [unavailable, setUnavailable] = useState<AIUnavailableState | null>(null);
  const [retryingAI, setRetryingAI] = useState(false);

  useEffect(() => {
    // 打开设置页时拉一次最新配置与熔断状态（每次打开都重新同步，避免使用过期状态）
    setTestResults({});
    void mailClient
      .getAIConfig()
      .then((c) => {
        setCfg(c);
        if (c.decisionConfigSource === 'env' || c.decisionProvider === 'typesafe') {
          setClassifierExpanded(true);
        }
        // 仅在用户已显式保存了非预设自定义地址时默认展开自定义输入框
        if (!c.decisionProvider && c.decisionConfigSource === 'settings') {
          setDecisionCustomExpanded(true);
        }
      })
      .catch((err) => setErrorMsg(err instanceof Error ? err.message : '加载 AI 助手配置失败'));
    void mailClient
      .getAIUnavailableState()
      .then((st) => setUnavailable(st?.unavailable ? st : null))
      .catch(() => setUnavailable(null));
    const off = mailClient.onAIUnavailable((st) => setUnavailable(st ?? null));
    return () => off();
  }, []);

  const handleRetryAI = async () => {
    if (retryingAI) return;
    setRetryingAI(true);
    setErrorMsg(null);
    try {
      const res = await mailClient.retryAIDecision('all');
      const count = Object.keys(res || {}).length;
      const st = await mailClient.getAIUnavailableState();
      setUnavailable(st?.unavailable ? st : null);
      if (st?.unavailable) {
        onToast('暂时仍连不上邮件智能分类服务，已安排稍后自动重试');
      } else {
        onToast(count > 0 ? `已重新连接并完成 ${count} 封邮件智能分类` : '已恢复连接邮件智能分类服务');
      }
    } catch (err) {
      const st = await mailClient.getAIUnavailableState().catch(() => null);
      setUnavailable(st?.unavailable ? st : null);
      onToast(err instanceof Error ? err.message : '重试邮件智能分类服务失败');
    } finally {
      setRetryingAI(false);
    }
  };

  if (!cfg) {
    return (
      <div className="flex items-center justify-center py-12 text-[12.5px] text-zinc-400">
        <Loader2 className="mr-2 h-4 w-4 animate-spin" />
        正在加载 AI 助手配置…
      </div>
    );
  }

  const handleSave = async (override?: Partial<AIConfig>, silent = false) => {
    const next = { ...cfg, ...(override || {}) };
    setSaving(true);
    setErrorMsg(null);
    try {
      const saved = await mailClient.saveAIConfig({
        enabled: next.enabled,
        decisionProvider: next.decisionProvider,
        decisionEndpoint: next.decisionEndpoint,
        decisionModel: next.decisionModel,
        decisionApiKey: decisionApiKey.trim() || undefined,
        llmEndpoint: next.llmEndpoint,
        llmModel: next.llmModel,
        llmApiKey: llmApiKey.trim() || undefined,
        intranetOnly: next.intranetOnly,
        replyTone: next.replyTone,
        followUpHours: next.followUpHours,
        autoAnalyzeOnSync: next.autoAnalyzeOnSync,
      });
      setCfg(saved);
      setDecisionApiKey('');
      setLlmApiKey('');
      if (!silent) {
        onToast('AI 助手配置已保存');
      }
      return true;
    } catch (err) {
      const msg = err instanceof Error ? err.message : '保存配置失败，请检查填写内容';
      setErrorMsg(msg);
      if (!silent) {
        onToast(msg);
      }
      return false;
    } finally {
      setSaving(false);
    }
  };

  const handleTest = async (target: 'decision' | 'llm') => {
    // 已有测试在跑（含从不可用提示里点「立即重试」）：忽略重复点击，避免状态错乱
    if (testing !== null) return;
    setTesting(target);
    setErrorMsg(null);
    try {
      // 先保存最新输入框中的地址与模型再执行连接测试
      const ok = await handleSave(undefined, true);
      if (!ok) return;
      const res = await mailClient.testAIConnection(target);
      setTestResults((prev) => ({ ...prev, [target]: res }));
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '连接测试失败，请检查地址与网络');
    } finally {
      setTesting(null);
    }
  };

  const decisionPresets =
    cfg.decisionPresets && cfg.decisionPresets.length > 0 ? cfg.decisionPresets : DEFAULT_DECISION_PRESETS;
  const activeDecisionPreset = decisionPresets.find((p) => p.id === cfg.decisionProvider);
  const isDecisionEnvManaged = cfg.decisionConfigSource === 'env';
  const isDecisionPublicEndpoint = cfg.decisionEndpoint.trim()
    ? !isLikelyLocalOrPrivateEndpoint(cfg.decisionEndpoint)
    : Boolean(activeDecisionPreset?.isPublic);
  const showDecisionEnvKeyHint =
    cfg.decisionKeySource === 'env' &&
    (cfg.decisionEnvVar !== 'TYPESAFE_API_KEY' || cfg.decisionProvider === 'typesafe');

  const applyPreset = (preset: LLMPreset) => {
    let nextIntranetOnly = preset.intranetOnly;
    let hint = preset.hint;
    if (preset.intranetOnly && isDecisionPublicEndpoint && !cfg.intranetOnly) {
      nextIntranetOnly = false;
      hint = `${preset.hint}（检测到下方「邮件智能分类服务」仍使用公网地址，已保留「仅限本机与公司内网」为关闭）`;
    }
    setCfg({
      ...cfg,
      llmEndpoint: preset.endpoint,
      llmModel: preset.model,
      intranetOnly: nextIntranetOnly,
    });
    setPresetHint(hint);
    setErrorMsg(null);
  };

  const applyDecisionPreset = (preset: AIDecisionPreset) => {
    let nextIntranetOnly = cfg.intranetOnly;
    let hint = preset.hint;
    const isLLMLocalOrIntranet =
      isLikelyLocalOrPrivateEndpoint(cfg.llmEndpoint) ||
      LLM_PRESETS.some((p) => p.intranetOnly && p.endpoint === cfg.llmEndpoint.trim());
    if (preset.isPublic) {
      nextIntranetOnly = false;
      hint = `已填入 ${preset.label} 并为你关闭上方「仅限本机与公司内网」，填写 API Key${preset.envVar ? `（或设置环境变量 ${preset.envVar}）` : ''}后点击保存生效`;
    } else if (isLLMLocalOrIntranet) {
      nextIntranetOnly = true;
    } else if (!cfg.intranetOnly) {
      hint = `${preset.hint}（检测到上方「阅读摘要与写信助手」仍使用公网地址，已保留「仅限本机与公司内网」为关闭）`;
    }
    setCfg({
      ...cfg,
      decisionProvider: preset.id,
      decisionEndpoint: preset.endpoint,
      decisionModel: preset.model,
      intranetOnly: nextIntranetOnly,
    });
    setDecisionPresetHint(hint);
    setDecisionCustomExpanded(false);
    setErrorMsg(null);
  };

  const renderTestBadge = (target: 'decision' | 'llm') => {
    const res = testResults[target];
    if (!res) return null;
    return (
      <div
        className={`mt-2.5 flex items-start gap-2 rounded-xl px-3 py-2 text-[11.5px] ${
          res.ok
            ? 'border border-emerald-500/20 bg-emerald-50/80 text-emerald-800'
            : 'border border-rose-500/20 bg-rose-50/80 text-rose-700'
        }`}
      >
        {res.ok ? (
          <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-600" />
        ) : (
          <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-500" />
        )}
        <span className="leading-relaxed">{res.message}</span>
      </div>
    );
  };

  return (
    <div className="space-y-4">
      {/* 1. 总开关与安心说明 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="flex items-start justify-between gap-4">
          <div>
            <div className="flex items-center gap-2 text-[13.5px] font-semibold text-zinc-900">
              <Sparkles className="h-4 w-4 text-blue-600" />
              <span>开启 AI 邮件助手</span>
              <span className="rounded-full bg-zinc-100 px-2 py-0.5 text-[10.5px] font-medium text-zinc-500">
                完全可选
              </span>
            </div>
            <p className="mt-1 text-[12px] leading-relaxed text-zinc-500">
              不开启也能正常收发全部邮件。开启后，AI 仅帮助你提炼要点、分类整理和起草回复，
              <strong className="font-medium text-zinc-700">绝不会自动发送或删除邮件</strong>。
            </p>
          </div>
          <button
            type="button"
            role="switch"
            aria-checked={cfg.enabled}
            onClick={() => void handleSave({ enabled: !cfg.enabled })}
            className={`relative mt-0.5 inline-flex h-6 w-11 shrink-0 items-center rounded-full transition ${
              cfg.enabled ? 'bg-blue-600' : 'bg-zinc-300'
            }`}
          >
            <span
              className={`inline-block h-4.5 w-4.5 transform rounded-full bg-white shadow transition ${
                cfg.enabled ? 'translate-x-5.5' : 'translate-x-0.5'
              }`}
            />
          </button>
        </div>

        <div className="mt-3 grid grid-cols-1 gap-2 border-t border-black/[0.05] pt-3 sm:grid-cols-2">
          <label className="flex cursor-pointer items-start justify-between gap-2 rounded-xl bg-zinc-50/90 px-3 py-2.5 text-[12px]">
            <div>
              <span className="flex items-center gap-1.5 font-medium text-zinc-800">
                <ShieldCheck className="h-3.5 w-3.5 text-emerald-600" />
                仅限本机与公司内网
              </span>
              <span className="mt-0.5 block text-[11px] text-zinc-500">
                拦截公网请求防邮件外泄；使用 DeepSeek 等云端接口时请关闭
              </span>
            </div>
            <input
              type="checkbox"
              checked={cfg.intranetOnly}
              onChange={(e) => setCfg({ ...cfg, intranetOnly: e.target.checked })}
              className="mt-0.5 h-3.5 w-3.5 shrink-0 accent-blue-600"
            />
          </label>
          <label className="flex cursor-pointer items-start justify-between gap-2 rounded-xl bg-zinc-50/90 px-3 py-2.5 text-[12px]">
            <div>
              <span className="flex items-center gap-1.5 font-medium text-zinc-800">
                <Activity className="h-3.5 w-3.5 text-blue-600" />
                收到新邮件自动分类
              </span>
              <span className="mt-0.5 block text-[11px] text-zinc-500">
                同步新邮件后自动整理进「今日聚焦」，减少红点干扰
              </span>
            </div>
            <input
              type="checkbox"
              checked={cfg.autoAnalyzeOnSync}
              onChange={(e) => setCfg({ ...cfg, autoAnalyzeOnSync: e.target.checked })}
              className="mt-0.5 h-3.5 w-3.5 shrink-0 accent-blue-600"
            />
          </label>
        </div>
      </div>

      {/* 2. 阅读摘要与写信助手（主要常用配置） */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="flex items-start justify-between gap-3">
          <div>
            <div className="flex items-center gap-2 text-[13px] font-semibold text-zinc-900">
              <Sparkles className="h-4 w-4 text-blue-600" />
              <span>阅读摘要与写信助手</span>
              <span className="rounded-full bg-blue-50 px-2 py-0.5 text-[10.5px] font-medium text-blue-700">
                推荐先配
              </span>
            </div>
            <p className="mt-0.5 text-[11.5px] text-zinc-500">
              帮您总结长邮件要点、生成快捷回复建议，以及在写信时扩写与润色（兼容 Ollama / LM Studio / DeepSeek / OpenAI）。
            </p>
          </div>
          <button
            type="button"
            disabled={testing !== null}
            onClick={() => void handleTest('llm')}
            className="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-black/[0.08] bg-zinc-50 px-2.5 py-1.5 text-[11.5px] font-medium text-zinc-700 transition hover:bg-zinc-100 disabled:opacity-50"
          >
            {testing === 'llm' ? (
              <Loader2 className="h-3 w-3 animate-spin text-blue-600" />
            ) : (
              <Activity className="h-3 w-3 text-blue-600" />
            )}
            <span>测试连接</span>
          </button>
        </div>

        {/* 一键预设模板 */}
        <div className="mt-3 flex flex-wrap items-center gap-1.5">
          <span className="text-[11px] text-zinc-400">快速填入常见服务：</span>
          {LLM_PRESETS.map((p) => (
            <button
              key={p.id}
              type="button"
              onClick={() => applyPreset(p)}
              className="rounded-lg border border-black/[0.07] bg-zinc-50/90 px-2.5 py-1 text-[11px] font-medium text-zinc-700 transition hover:border-blue-500/35 hover:bg-blue-50/50 hover:text-blue-700"
            >
              {p.label}
            </button>
          ))}
        </div>

        {presetHint && (
          <div className="mt-2 flex items-center gap-1.5 rounded-lg bg-blue-50/70 px-2.5 py-1.5 text-[11px] text-blue-800">
            <HelpCircle className="h-3.5 w-3.5 shrink-0 text-blue-600" />
            <span>{presetHint}</span>
          </div>
        )}

        <div className="mt-3 grid grid-cols-2 gap-2.5 text-[12px]">
          <label className="col-span-2 block">
            <span className="mb-1 flex items-center justify-between text-[11px] font-medium text-zinc-600">
              <span>
                接口地址 <span className="text-rose-500">*</span>
              </span>
              <span className="font-normal text-zinc-400">OpenAI 兼容 /v1/chat/completions 地址</span>
            </span>
            <input
              value={cfg.llmEndpoint}
              onChange={(e) => setCfg({ ...cfg, llmEndpoint: e.target.value })}
              placeholder="http://127.0.0.1:11434/v1/chat/completions"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-600">
              模型名称 <span className="text-rose-500">*</span>
            </span>
            <input
              value={cfg.llmModel}
              onChange={(e) => setCfg({ ...cfg, llmModel: e.target.value })}
              placeholder="例如：deepseek-chat / qwen2.5:14b"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-600">
              API Key（本机服务可留空{cfg.llmHasKey ? ' · 已存钥匙串' : ''}）
            </span>
            <input
              type="password"
              value={llmApiKey}
              onChange={(e) => setLlmApiKey(e.target.value)}
              placeholder={cfg.llmHasKey ? '••••••••（留空保持不变）' : '可选，加密存入系统钥匙串'}
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
        </div>
        {renderTestBadge('llm')}
        {unavailable?.unavailable && unavailable.scope === 'llm' && (
          <div className="mt-2.5">
            {/* 重试即「测试连接」：按钮跟随 testing 状态显示进行中并禁用，避免重复点击 */}
            <AIUnavailableHint
              state={unavailable}
              retrying={testing !== null}
              onRetry={() => void handleTest('llm')}
            />
          </div>
        )}
      </div>

      {/* 3. 邮件智能分类（可选，折叠默认收起以减少首次上手门槛） */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="flex items-start justify-between gap-3">
          <button
            type="button"
            aria-expanded={classifierExpanded}
            onClick={() => setClassifierExpanded((v) => !v)}
            className="flex flex-1 items-start gap-2 text-left"
          >
            {classifierExpanded ? (
              <ChevronDown className="mt-0.5 h-4 w-4 shrink-0 text-zinc-400" />
            ) : (
              <ChevronRight className="mt-0.5 h-4 w-4 shrink-0 text-zinc-400" />
            )}
            <div>
              <div className="flex items-center gap-2 text-[13px] font-semibold text-zinc-900">
                <Cpu className="h-4 w-4 text-indigo-600" />
                <span>邮件智能分类服务</span>
                {isDecisionEnvManaged ? (
                  <span className="rounded-full bg-indigo-50 px-2 py-0.5 text-[10.5px] font-medium text-indigo-700">
                    环境变量预填
                  </span>
                ) : activeDecisionPreset ? (
                  <span className="rounded-full bg-zinc-100 px-2 py-0.5 text-[10.5px] font-medium text-zinc-600">
                    {activeDecisionPreset.label}
                  </span>
                ) : (
                  <span className="rounded-full bg-zinc-100 px-2 py-0.5 text-[10.5px] font-medium text-zinc-500">
                    可选 · 进阶
                  </span>
                )}
              </div>
              <p className="mt-0.5 text-[11.5px] text-zinc-500">
                快速识别「待你行动 / 系统待办 / 仅抄送 / 通知邮件」并驱动「今日聚焦」自动分拣；不配也不影响上方阅读摘要与写信功能。
              </p>
            </div>
          </button>
          {classifierExpanded && (
            <button
              type="button"
              disabled={testing !== null}
              onClick={() => void handleTest('decision')}
              className="inline-flex shrink-0 items-center gap-1.5 rounded-lg border border-black/[0.08] bg-zinc-50 px-2.5 py-1.5 text-[11.5px] font-medium text-zinc-700 transition hover:bg-zinc-100 disabled:opacity-50"
            >
              {testing === 'decision' ? (
                <Loader2 className="h-3 w-3 animate-spin text-blue-600" />
              ) : (
                <Activity className="h-3 w-3 text-indigo-600" />
              )}
              <span>测试连接</span>
            </button>
          )}
        </div>

        {classifierExpanded && (
          <div className="mt-3 space-y-3 border-t border-black/[0.05] pt-3 text-[12px]">
            {isDecisionEnvManaged ? (
              <>
                <div className="rounded-xl border border-indigo-500/15 bg-indigo-50/50 px-3 py-2.5 text-[11.5px] text-zinc-700">
                  <div className="grid grid-cols-2 gap-x-4 gap-y-1.5">
                    <div>
                      <span className="text-zinc-400">当前供应商：</span>
                      <span className="font-medium text-zinc-900">
                        {activeDecisionPreset
                          ? activeDecisionPreset.label
                          : cfg.decisionEnvWarning && cfg.decisionProvider
                            ? `未识别预设（${cfg.decisionProvider}）`
                            : '自定义环境变量'}
                      </span>
                    </div>
                    <div>
                      <span className="text-zinc-400">模型名称：</span>
                      <span className="font-mono text-[11px] text-zinc-900">{cfg.decisionModel}</span>
                    </div>
                    <div className="col-span-2">
                      <span className="text-zinc-400">接口地址：</span>
                      <span className="break-all font-mono text-[11px] text-zinc-900">{cfg.decisionEndpoint}</span>
                    </div>
                    <div className="col-span-2">
                      <span className="text-zinc-400">密钥来源：</span>
                      <span className="font-medium text-zinc-800">
                        {cfg.decisionKeySource === 'env'
                          ? `环境变量 ${cfg.decisionEnvVar || 'API Key'}（未写入本地数据库与钥匙串）`
                          : cfg.decisionKeySource === 'keychain'
                            ? '系统钥匙串'
                            : '未检测到密钥'}
                      </span>
                    </div>
                  </div>
                  <p className="mt-2 border-t border-indigo-500/10 pt-2 text-[11px] text-zinc-500">
                    如需改为在设置页手动管理，请取消设置对应环境变量后重启应用。
                  </p>
                </div>

                {cfg.decisionEnvWarning && (
                  <div className="flex items-start gap-2 rounded-xl border border-amber-500/25 bg-amber-50/80 px-3 py-2 text-[11.5px] text-amber-800">
                    <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600" />
                    <span className="leading-relaxed">{cfg.decisionEnvWarning}</span>
                  </div>
                )}

                {(!cfg.enabled || (isDecisionPublicEndpoint && cfg.intranetOnly)) && (
                  <div className="flex items-start gap-2 rounded-xl border border-amber-500/25 bg-amber-50/80 px-3 py-2 text-[11.5px] text-amber-800">
                    <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-600" />
                    <span className="leading-relaxed">
                      环境变量仅预填配置，不会自动关闭内网保护或开启 AI；请先确认上方
                      {isDecisionPublicEndpoint && cfg.intranetOnly ? '「仅限本机与公司内网」（需关闭）' : ''}
                      {isDecisionPublicEndpoint && cfg.intranetOnly && !cfg.enabled ? '与' : ''}
                      {!cfg.enabled ? '「开启 AI 邮件助手」（需开启）' : ''}
                      并保存生效。
                    </span>
                  </div>
                )}

                {renderTestBadge('decision')}
              </>
            ) : (
              <>
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="text-[11px] text-zinc-400">快速填入分类服务：</span>
                  {decisionPresets.map((p) => {
                    const selected = cfg.decisionProvider === p.id;
                    return (
                      <button
                        key={p.id}
                        type="button"
                        onClick={() => applyDecisionPreset(p)}
                        className={`rounded-lg border px-2.5 py-1 text-[11px] font-medium transition ${
                          selected
                            ? 'border-indigo-500/40 bg-indigo-50 text-indigo-700'
                            : 'border-black/[0.07] bg-zinc-50/90 text-zinc-700 hover:border-indigo-500/35 hover:bg-indigo-50/40 hover:text-indigo-700'
                        }`}
                      >
                        {p.label}
                      </button>
                    );
                  })}
                </div>

                {decisionPresetHint && (
                  <div className="flex items-center gap-1.5 rounded-lg bg-indigo-50/70 px-2.5 py-1.5 text-[11px] text-indigo-800">
                    <HelpCircle className="h-3.5 w-3.5 shrink-0 text-indigo-600" />
                    <span>{decisionPresetHint}</span>
                  </div>
                )}

                <label className="block">
                  <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                    API Key（
                    {showDecisionEnvKeyHint
                      ? `已由环境变量 ${cfg.decisionEnvVar || 'API Key'} 提供`
                      : cfg.decisionHasKey
                        ? '已存钥匙串'
                        : '可选'}
                    ）
                  </span>
                  <input
                    type="password"
                    value={decisionApiKey}
                    onChange={(e) => setDecisionApiKey(e.target.value)}
                    placeholder={
                      showDecisionEnvKeyHint
                        ? `留空即可直接使用环境变量 ${cfg.decisionEnvVar || 'API Key'}，填写则覆盖存入钥匙串`
                        : cfg.decisionHasKey
                          ? '••••••••（留空保持不变）'
                          : '本机服务可留空；TypeSafe 可填写或设 TYPESAFE_API_KEY'
                    }
                    className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
                  />
                </label>

                <button
                  type="button"
                  aria-expanded={decisionCustomExpanded}
                  onClick={() => setDecisionCustomExpanded((v) => !v)}
                  className="flex items-center gap-1 text-[11px] font-medium text-zinc-500 transition hover:text-zinc-800"
                >
                  {decisionCustomExpanded ? (
                    <ChevronDown className="h-3 w-3" />
                  ) : (
                    <ChevronRight className="h-3 w-3" />
                  )}
                  <span>自定义接口地址与模型</span>
                </button>

                {decisionCustomExpanded && (
                  <div className="grid grid-cols-2 gap-2.5">
                    <label className="col-span-2 block">
                      <span className="mb-1 flex items-center justify-between text-[11px] font-medium text-zinc-600">
                        <span>分类服务地址</span>
                        <span className="font-normal text-zinc-400">兼容高速结构化分类接口（/v1/systemone）</span>
                      </span>
                      <input
                        value={cfg.decisionEndpoint}
                        onChange={(e) => {
                          setCfg({ ...cfg, decisionProvider: '', decisionEndpoint: e.target.value });
                          setDecisionPresetHint(null);
                        }}
                        placeholder="http://127.0.0.1:8000/v1/systemone"
                        className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
                      />
                    </label>
                    <label className="col-span-2 block">
                      <span className="mb-1 block text-[11px] font-medium text-zinc-600">模型名称</span>
                      <input
                        value={cfg.decisionModel}
                        onChange={(e) => {
                          setCfg({ ...cfg, decisionProvider: '', decisionModel: e.target.value });
                          setDecisionPresetHint(null);
                        }}
                        placeholder="decision-model"
                        className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
                      />
                    </label>
                  </div>
                )}

                {renderTestBadge('decision')}
              </>
            )}
          </div>
        )}

        {/* 决策服务熔断中：一条中性提示 + 手动重试，而不是把连接失败渲染成配置错误 */}
        {unavailable?.unavailable && (unavailable.scope ?? 'decision') === 'decision' && (
          <div className="mt-3">
            <AIUnavailableHint state={unavailable} retrying={retryingAI} onRetry={() => void handleRetryAI()} />
          </div>
        )}
      </div>

      {/* 4. 更多偏好（折叠） + 保存操作栏 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <button
          type="button"
          onClick={() => setAdvancedExpanded((v) => !v)}
          className="flex w-full items-center justify-between text-left text-[12.5px] font-medium text-zinc-700"
        >
          <span className="flex items-center gap-1.5">
            {advancedExpanded ? (
              <ChevronDown className="h-3.5 w-3.5 text-zinc-400" />
            ) : (
              <ChevronRight className="h-3.5 w-3.5 text-zinc-400" />
            )}
            <span>更多偏好（写信语气与跟进提醒时间）</span>
          </span>
          <span className="text-[11px] font-normal text-zinc-400">
            {cfg.replyTone === 'concise'
              ? '简洁干练'
              : cfg.replyTone === 'warm'
                ? '温和友好'
                : '正式商务'}{' '}
            · 超 {cfg.followUpHours} 小时未回提醒
          </span>
        </button>

        {advancedExpanded && (
          <div className="mt-3 grid grid-cols-2 gap-3 border-t border-black/[0.05] pt-3 text-[12px]">
            <label className="block">
              <span className="mb-1 block text-[11px] font-medium text-zinc-600">AI 写信默认语气</span>
              <select
                value={cfg.replyTone}
                onChange={(e) => setCfg({ ...cfg, replyTone: e.target.value })}
                className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[12px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
              >
                <option value="concise">简洁干练（推荐）</option>
                <option value="warm">温和友好</option>
                <option value="formal">正式商务</option>
              </select>
            </label>
            <label className="block">
              <span className="mb-1 block text-[11px] font-medium text-zinc-600">
                发出邮件未获回复提醒（小时）
              </span>
              <input
                type="number"
                min={6}
                max={336}
                value={cfg.followUpHours}
                onChange={(e) => setCfg({ ...cfg, followUpHours: Number(e.target.value) || 48 })}
                className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[12px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
              />
            </label>
          </div>
        )}

        {errorMsg && (
          <div className="mt-3 flex items-start gap-2 rounded-xl border border-rose-500/20 bg-rose-50 px-3 py-2 text-[11.5px] text-rose-700">
            <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-500" />
            <span>{errorMsg}</span>
          </div>
        )}

        <div className="mt-3 flex items-center justify-between border-t border-black/[0.05] pt-3">
          <span className="text-[11px] text-zinc-400">
            所有密钥仅加密存于 macOS 钥匙串；AI 仅生成草稿，绝不自动发信。
          </span>
          <button
            type="button"
            disabled={saving}
            onClick={() => void handleSave()}
            className="inline-flex items-center gap-1.5 rounded-xl bg-zinc-900 px-4 py-1.5 text-[12px] font-medium text-white transition hover:bg-zinc-700 disabled:opacity-50"
          >
            {saving ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Check className="h-3.5 w-3.5" />}
            <span>保存配置</span>
          </button>
        </div>
      </div>
    </div>
  );
};
