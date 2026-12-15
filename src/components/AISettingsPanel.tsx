import React, { useEffect, useState } from 'react';
import {
  Activity,
  Check,
  CheckCircle2,
  Cpu,
  Loader2,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
} from 'lucide-react';
import { AIConfig, AITestResult, mailClient } from '../services/mailClient';

interface AISettingsPanelProps {
  onToast: (msg: string) => void;
}

export const AISettingsPanel: React.FC<AISettingsPanelProps> = ({ onToast }) => {
  const [cfg, setCfg] = useState<AIConfig | null>(null);
  const [decisionApiKey, setDecisionApiKey] = useState('');
  const [llmApiKey, setLlmApiKey] = useState('');
  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState<'decision' | 'llm' | null>(null);
  const [testResults, setTestResults] = useState<Record<string, AITestResult>>({});
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  useEffect(() => {
    void mailClient
      .getAIConfig()
      .then((c) => setCfg(c))
      .catch((err) => setErrorMsg(err instanceof Error ? err.message : '加载 AI 配置失败'));
  }, []);

  if (!cfg) {
    return (
      <div className="flex items-center justify-center py-12 text-[12.5px] text-zinc-400">
        <Loader2 className="mr-2 h-4 w-4 animate-spin" />
        正在加载双层 AI 模型配置…
      </div>
    );
  }

  const handleSave = async (override?: Partial<AIConfig>) => {
    const next = { ...cfg, ...(override || {}) };
    setSaving(true);
    setErrorMsg(null);
    try {
      const saved = await mailClient.saveAIConfig({
        enabled: next.enabled,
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
      onToast('AI 双层模型配置已保存');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '保存配置失败');
    } finally {
      setSaving(false);
    }
  };

  const handleTest = async (target: 'decision' | 'llm') => {
    setTesting(target);
    setErrorMsg(null);
    try {
      // 先保存最新输入框中的地址与模型再测连通
      await handleSave();
      const res = await mailClient.testAIConnection(target);
      setTestResults((prev) => ({ ...prev, [target]: res }));
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : '连通测试失败');
    } finally {
      setTesting(null);
    }
  };

  const renderTestBadge = (target: 'decision' | 'llm') => {
    const res = testResults[target];
    if (!res) return null;
    return (
      <div
        className={`mt-2 flex items-start gap-1.5 rounded-xl px-2.5 py-2 text-[11.5px] ${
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
        <span className="leading-snug">{res.message}</span>
      </div>
    );
  };

  return (
    <div className="space-y-4">
      {/* 总开关与安全护栏 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="flex items-center justify-between gap-3">
          <div>
            <div className="flex items-center gap-2 text-[13.5px] font-semibold text-zinc-900">
              <Sparkles className="h-4 w-4 text-blue-600" />
              <span>启用 AI 双层推理引擎（System 1 + System 2）</span>
            </div>
            <p className="mt-1 text-[11.5px] text-zinc-500">
              可接入本机或企业内网 AI 网关（如 Ollama / vLLM / LM Studio / 企业代理）：System 1 负责毫秒级分类分流，System 2（OpenAI 兼容大模型）负责深度摘要与草稿生成（绝不自动发信）。
            </p>
          </div>
          <button
            type="button"
            onClick={() => void handleSave({ enabled: !cfg.enabled })}
            className={`relative inline-flex h-6 w-11 shrink-0 items-center rounded-full transition ${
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

        <div className="mt-3 grid grid-cols-2 gap-2.5 border-t border-black/[0.05] pt-3">
          <label className="flex cursor-pointer items-center justify-between rounded-xl bg-zinc-50/90 px-3 py-2 text-[12px]">
            <span className="flex items-center gap-1.5 font-medium text-zinc-700">
              <ShieldCheck className="h-3.5 w-3.5 text-emerald-600" />
              纯内网硬隔离（仅放行本机/内网）
            </span>
            <input
              type="checkbox"
              checked={cfg.intranetOnly}
              onChange={(e) => setCfg({ ...cfg, intranetOnly: e.target.checked })}
              className="h-3.5 w-3.5 accent-blue-600"
            />
          </label>
          <label className="flex cursor-pointer items-center justify-between rounded-xl bg-zinc-50/90 px-3 py-2 text-[12px]">
            <span className="flex items-center gap-1.5 font-medium text-zinc-700">
              <Activity className="h-3.5 w-3.5 text-blue-600" />
              同步新邮件后自动智能分流
            </span>
            <input
              type="checkbox"
              checked={cfg.autoAnalyzeOnSync}
              onChange={(e) => setCfg({ ...cfg, autoAnalyzeOnSync: e.target.checked })}
              className="h-3.5 w-3.5 accent-blue-600"
            />
          </label>
        </div>
      </div>

      {/* System 1: 决策模型 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-[13px] font-semibold text-zinc-900">
            <Cpu className="h-4 w-4 text-indigo-600" />
            <span>System 1 · 决策模型（TypeSafe System One）</span>
          </div>
          <button
            type="button"
            disabled={testing !== null}
            onClick={() => void handleTest('decision')}
            className="inline-flex items-center gap-1.5 rounded-lg border border-black/[0.08] bg-zinc-50 px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 transition hover:bg-zinc-100 disabled:opacity-50"
          >
            {testing === 'decision' ? (
              <Loader2 className="h-3 w-3 animate-spin text-blue-600" />
            ) : (
              <Activity className="h-3 w-3 text-indigo-600" />
            )}
            <span>测试连通</span>
          </button>
        </div>

        <div className="mt-3 grid grid-cols-2 gap-2.5 text-[12px]">
          <label className="col-span-2 block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">System One 接口地址</span>
            <input
              value={cfg.decisionEndpoint}
              onChange={(e) => setCfg({ ...cfg, decisionEndpoint: e.target.value })}
              placeholder="http://127.0.0.1:8000/v1/systemone"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">模型 ID</span>
            <input
              value={cfg.decisionModel}
              onChange={(e) => setCfg({ ...cfg, decisionModel: e.target.value })}
              placeholder="decision-model"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">
              API Key（本机免鉴权服务可留空{cfg.decisionHasKey ? ' · 已存钥匙串' : ''}）
            </span>
            <input
              type="password"
              value={decisionApiKey}
              onChange={(e) => setDecisionApiKey(e.target.value)}
              placeholder={cfg.decisionHasKey ? '••••••••（留空保持不变）' : '可选'}
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
        </div>
        {renderTestBadge('decision')}
      </div>

      {/* System 2: 大模型 (OpenAI 兼容) */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-[13px] font-semibold text-zinc-900">
            <Sparkles className="h-4 w-4 text-blue-600" />
            <span>System 2 · 大模型（OpenAI 兼容 Chat Completions）</span>
          </div>
          <button
            type="button"
            disabled={testing !== null}
            onClick={() => void handleTest('llm')}
            className="inline-flex items-center gap-1.5 rounded-lg border border-black/[0.08] bg-zinc-50 px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 transition hover:bg-zinc-100 disabled:opacity-50"
          >
            {testing === 'llm' ? (
              <Loader2 className="h-3 w-3 animate-spin text-blue-600" />
            ) : (
              <Activity className="h-3 w-3 text-blue-600" />
            )}
            <span>测试连通</span>
          </button>
        </div>

        <div className="mt-3 grid grid-cols-2 gap-2.5 text-[12px]">
          <label className="col-span-2 block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">Chat Completions 接口地址</span>
            <input
              value={cfg.llmEndpoint}
              onChange={(e) => setCfg({ ...cfg, llmEndpoint: e.target.value })}
              placeholder="http://127.0.0.1:11434/v1/chat/completions"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">模型 ID</span>
            <input
              value={cfg.llmModel}
              onChange={(e) => setCfg({ ...cfg, llmModel: e.target.value })}
              placeholder="deepseek-chat"
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 font-mono text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">
              API Key（本机免鉴权服务可留空{cfg.llmHasKey ? ' · 已存钥匙串' : ''}）
            </span>
            <input
              type="password"
              value={llmApiKey}
              onChange={(e) => setLlmApiKey(e.target.value)}
              placeholder={cfg.llmHasKey ? '••••••••（留空保持不变）' : '可选'}
              className="w-full rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[11.5px] text-zinc-900 focus:border-blue-400 focus:bg-white focus:outline-none"
            />
          </label>
        </div>
        {renderTestBadge('llm')}
      </div>

      {/* 回复语气与跟进雷达偏好 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white p-4">
        <div className="grid grid-cols-2 gap-3 text-[12px]">
          <label className="block">
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">AI 拟稿默认语气</span>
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
            <span className="mb-1 block text-[11px] font-medium text-zinc-500">
              跟进雷达超期阈值（小时）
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

        {errorMsg && (
          <div className="mt-3 rounded-xl border border-rose-500/20 bg-rose-50 px-3 py-2 text-[11.5px] text-rose-700">
            {errorMsg}
          </div>
        )}

        <div className="mt-3 flex items-center justify-between border-t border-black/[0.05] pt-3">
          <span className="text-[11px] text-zinc-400">
            Local MCP Server 暂缓，当前 AI 最高权限严格限定为 Draft-Only（仅生成草稿）。
          </span>
          <button
            type="button"
            disabled={saving}
            onClick={() => void handleSave()}
            className="inline-flex items-center gap-1.5 rounded-xl bg-zinc-900 px-3.5 py-1.5 text-[12px] font-medium text-white transition hover:bg-zinc-700 disabled:opacity-50"
          >
            {saving ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Check className="h-3.5 w-3.5" />}
            <span>保存配置</span>
          </button>
        </div>
      </div>
    </div>
  );
};
