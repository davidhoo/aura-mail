import React, { useCallback, useEffect, useMemo, useState } from 'react';
import {
  Check,
  Copy,
  KeyRound,
  Loader2,
  Lock,
  Plug,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
  Trash2,
} from 'lucide-react';
import {
  Account,
  mailClient,
  MCPAuditLog,
  MCPConfig,
  MCPPermissions,
} from '../services/mailClient';
import { copyTextToClipboard } from '../utils/clipboard';

type SnippetFormat = 'json' | 'claude-cli' | 'codex-toml';
type AuditFilter = 'all' | 'allowed' | 'blocked';

interface MCPSettingsPanelProps {
  accounts: Account[];
  onAccountUpdated: (account: Account) => void;
  onToast: (msg: string) => void;
}

const DEFAULT_CONFIG: MCPConfig = {
  enabled: false,
  host: '127.0.0.1',
  port: 41327,
  piiRedaction: true,
  permissions: {
    readEmails: true,
    readAttachments: false,
    createDrafts: true,
    blockSensitiveHR: true,
  },
  hasToken: false,
  running: false,
};

function buildPlaceholderSnippet(format: SnippetFormat, port: number): string {
  const endpoint = `http://127.0.0.1:${port}/mcp`;
  if (format === 'claude-cli') {
    return `claude mcp add --transport http aura-mail ${endpoint} --header "Authorization: Bearer <点击右侧按钮复制真实密钥>"`;
  }
  if (format === 'codex-toml') {
    return `[mcp_servers.aura-mail]\nurl = "${endpoint}"\nhttp_headers = { Authorization = "Bearer <点击右侧按钮复制真实密钥>" }`;
  }
  return JSON.stringify(
    {
      mcpServers: {
        'aura-mail': {
          url: endpoint,
          headers: {
            Authorization: 'Bearer <点击右侧按钮复制真实密钥>',
          },
        },
      },
    },
    null,
    2
  );
}

function formatAuditTime(unixMs: number): string {
  if (!unixMs) return '';
  const d = new Date(unixMs);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export const MCPSettingsPanel: React.FC<MCPSettingsPanelProps> = ({
  accounts,
  onAccountUpdated,
  onToast,
}) => {
  const [config, setConfig] = useState<MCPConfig>(DEFAULT_CONFIG);
  const [portInput, setPortInput] = useState('41327');
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [rotating, setRotating] = useState(false);
  const [snippetFormat, setSnippetFormat] = useState<SnippetFormat>('json');
  const [copiedSnippet, setCopiedSnippet] = useState(false);
  const [logs, setLogs] = useState<MCPAuditLog[]>([]);
  const [logsLoading, setLogsLoading] = useState(false);
  const [auditFilter, setAuditFilter] = useState<AuditFilter>('all');
  const [togglingAccountId, setTogglingAccountId] = useState<string | null>(null);
  const [errorMsg, setErrorMsg] = useState<string | null>(null);

  const loadLogs = useCallback(async () => {
    setLogsLoading(true);
    try {
      const next = await mailClient.listMCPAuditLogs(120);
      setLogs(next);
    } catch {
      // 忽略瞬时读取错误
    } finally {
      setLogsLoading(false);
    }
  }, []);

  useEffect(() => {
    let active = true;
    setLoading(true);
    Promise.all([mailClient.getMCPConfig(), mailClient.listMCPAuditLogs(120)])
      .then(([cfg, nextLogs]) => {
        if (!active) return;
        setConfig(cfg);
        setPortInput(String(cfg.port || 41327));
        setLogs(nextLogs);
      })
      .catch((err) => {
        if (!active) return;
        setErrorMsg(err instanceof Error ? err.message : String(err));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, []);

  const persistConfig = async (next: MCPConfig, successToast: string) => {
    setSaving(true);
    setErrorMsg(null);
    try {
      const saved = await mailClient.saveMCPConfig(next);
      setConfig(saved);
      setPortInput(String(saved.port));
      onToast(successToast);
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      setErrorMsg(msg);
      // 失败后仍拉取最新状态，保证运行态与后端一致
      const current = await mailClient.getMCPConfig().catch(() => null);
      if (current) setConfig(current);
    } finally {
      setSaving(false);
    }
  };

  const handleToggleEnabled = () => {
    const nextEnabled = !config.enabled;
    void persistConfig(
      { ...config, enabled: nextEnabled },
      nextEnabled ? 'Local MCP Server 已启动（仅监听 127.0.0.1）' : 'Local MCP Server 已停止'
    );
  };

  const handleApplyPort = () => {
    const parsed = Number.parseInt(portInput.trim(), 10);
    if (!Number.isFinite(parsed) || parsed < 1024 || parsed > 65535) {
      setErrorMsg('监听端口必须是 1024–65535 之间的整数');
      return;
    }
    void persistConfig({ ...config, port: parsed }, `已更新监听端口为 ${parsed}`);
  };

  const handleTogglePermission = (key: keyof MCPPermissions) => {
    const nextPerms: MCPPermissions = {
      ...config.permissions,
      [key]: !config.permissions[key],
    };
    void persistConfig({ ...config, permissions: nextPerms }, '已更新 MCP 权限设置');
  };

  const handleTogglePIIRedaction = () => {
    void persistConfig(
      { ...config, piiRedaction: !config.piiRedaction },
      !config.piiRedaction ? '已开启本地 PII 预脱敏' : '已关闭本地 PII 预脱敏'
    );
  };

  const handleRotateToken = async () => {
    setRotating(true);
    setErrorMsg(null);
    try {
      const next = await mailClient.rotateMCPToken();
      setConfig(next);
      onToast('已轮换 Bearer 密钥，旧密钥立即失效，请重新复制配置');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setRotating(false);
    }
  };

  const handleCopySnippet = async () => {
    setErrorMsg(null);
    try {
      const snippet = await mailClient.buildMCPClientSnippet(snippetFormat);
      const ok = await copyTextToClipboard(snippet);
      // 无论写入剪贴板是否成功，都刷新一次配置以确保首次懒生成后显示最新脱敏尾号
      const fresh = await mailClient.getMCPConfig().catch(() => null);
      if (fresh) setConfig(fresh);
      if (!ok) {
        onToast('写入剪贴板失败，请重试');
        return;
      }
      setCopiedSnippet(true);
      onToast('已复制带真实密钥的接入配置到剪贴板');
      window.setTimeout(() => setCopiedSnippet(false), 1800);
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    }
  };

  const handleToggleAccountMCP = async (acc: Account) => {
    setTogglingAccountId(acc.id);
    setErrorMsg(null);
    try {
      const updated = await mailClient.setAccountMCPAccessible(acc.id, !acc.mcpAccessible);
      onAccountUpdated(updated);
      onToast(
        updated.mcpAccessible
          ? `已允许 MCP 访问「${updated.label}」`
          : `已撤销 MCP 对「${updated.label}」的访问权限`
      );
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    } finally {
      setTogglingAccountId(null);
    }
  };

  const handleClearLogs = async () => {
    try {
      await mailClient.clearMCPAuditLogs();
      setLogs([]);
      onToast('已清空本地 MCP 审计日志');
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : String(err));
    }
  };

  const filteredLogs = useMemo(() => {
    if (auditFilter === 'all') return logs;
    if (auditFilter === 'allowed') return logs.filter((l) => l.status === 'allowed');
    return logs.filter((l) => l.status === 'blocked' || l.status === 'error');
  }, [auditFilter, logs]);

  if (loading) {
    return (
      <div className="flex items-center justify-center gap-2 py-16 text-[13px] text-zinc-500">
        <Loader2 className="h-4 w-4 animate-spin" />
        <span>正在加载 Local MCP Server 配置…</span>
      </div>
    );
  }

  const placeholderSnippet = buildPlaceholderSnippet(snippetFormat, config.port || 41327);

  return (
    <div className="space-y-4">
      {/* 永久 Draft-Only 硬护栏提示条 */}
      <div className="flex items-start gap-2.5 rounded-2xl border border-indigo-500/20 bg-indigo-50/70 px-4 py-3 text-[12px] text-indigo-900">
        <Lock className="mt-0.5 h-4 w-4 shrink-0 text-indigo-600" />
        <div className="leading-relaxed">
          <div className="font-semibold">永久 Draft-Only 安全边界（不可关闭）</div>
          <p className="mt-0.5 text-indigo-800/90">
            Local MCP Server 仅监听本机回环地址 <code className="rounded bg-indigo-500/10 px-1 py-0.5 text-[11px]">127.0.0.1</code>，
            强制校验 Host、拒绝浏览器 Origin 并验证 Bearer 密钥，所有邮件内容均强制包裹 <code className="rounded bg-indigo-500/10 px-1 py-0.5 text-[11px]">&lt;untrusted_email_content&gt;</code> 防注入边界。外部 Agent 绝无发送、删除、移动邮件或修改目录的权限，仅能写入本地草稿箱等待你人工确认。
          </p>
        </div>
      </div>

      {errorMsg && (
        <div className="flex items-start gap-2 rounded-xl border border-rose-500/25 bg-rose-50/85 px-3.5 py-2.5 text-[12px] text-rose-700">
          <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0" />
          <span className="min-w-0 flex-1">{errorMsg}</span>
        </div>
      )}

      {/* 1. 服务运行状态与监听端口 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/85 p-4">
        <div className="flex items-center justify-between gap-3">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2">
              <Plug className={`h-4 w-4 ${config.running ? 'text-emerald-600' : 'text-zinc-400'}`} />
              <span className="text-[13.5px] font-semibold text-zinc-900">
                Local MCP Server（Streamable HTTP）
              </span>
              <span
                className={`inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[10.5px] font-medium ${
                  config.running
                    ? 'bg-emerald-500/12 text-emerald-700'
                    : 'bg-zinc-500/10 text-zinc-500'
                }`}
              >
                <span
                  className={`h-1.5 w-1.5 rounded-full ${
                    config.running ? 'bg-emerald-500' : 'bg-zinc-400'
                  }`}
                />
                {config.running ? `运行中 · ${config.listenAddr}` : '未运行'}
              </span>
            </div>
            <p className="mt-1 text-[12px] text-zinc-500">
              默认关闭；开启后可让本机 Antigravity、Claude Code、Codex、Cursor 等 Agent 通过 HTTP 安全读取已授权邮件。
            </p>
          </div>
          <button
            type="button"
            role="switch"
            disabled={saving || rotating}
            onClick={handleToggleEnabled}
            aria-checked={config.enabled}
            aria-label="开关 Local MCP Server"
            className={`relative h-6 w-11 shrink-0 rounded-full transition disabled:opacity-50 ${
              config.enabled ? 'bg-indigo-600' : 'bg-zinc-300'
            }`}
          >
            <span
              className={`absolute top-0.5 left-0.5 h-5 w-5 rounded-full bg-white shadow-xs transition-transform ${
                config.enabled ? 'translate-x-5' : 'translate-x-0'
              }`}
            />
          </button>
        </div>

        <div className="mt-3.5 flex flex-wrap items-center gap-2 border-t border-black/[0.05] pt-3">
          <span className="text-[12px] text-zinc-500">监听地址</span>
          <code className="rounded-lg border border-black/[0.06] bg-zinc-50 px-2.5 py-1 text-[12px] text-zinc-700">
            http://127.0.0.1:
          </code>
          <input
            type="number"
            min={1024}
            max={65535}
            aria-label="Local MCP Server 监听端口"
            value={portInput}
            onChange={(e) => setPortInput(e.target.value)}
            className="w-24 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1 text-[12px] tabular-nums text-zinc-800 focus:border-indigo-400 focus:outline-none"
          />
          <code className="text-[12px] text-zinc-400">/mcp</code>
          <button
            type="button"
            disabled={saving || rotating}
            onClick={handleApplyPort}
            className="ml-auto rounded-lg border border-black/[0.08] bg-white px-3 py-1 text-[12px] font-medium text-zinc-700 transition hover:bg-zinc-50 disabled:opacity-50"
          >
            应用端口
          </button>
        </div>
        {config.lastError && (
          <p className="mt-2 text-[11.5px] text-rose-600">最近错误：{config.lastError}</p>
        )}
      </div>

      {/* 2. 访问密钥与一键复制配置 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/85 p-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <KeyRound className="h-4 w-4 text-zinc-500" />
            <span className="text-[13px] font-semibold text-zinc-900">访问密钥与接入配置</span>
            <code className="rounded-md bg-zinc-100 px-2 py-0.5 text-[11px] tabular-nums text-zinc-600">
              {config.hasToken ? config.tokenHint : '尚未生成（首次开启或复制时自动生成）'}
            </code>
          </div>
          <button
            type="button"
            disabled={rotating || saving}
            onClick={() => void handleRotateToken()}
            className="inline-flex items-center gap-1 rounded-lg border border-black/[0.08] bg-white px-2.5 py-1 text-[11.5px] font-medium text-zinc-700 transition hover:bg-zinc-50 disabled:opacity-50"
          >
            {rotating ? <Loader2 className="h-3 w-3 animate-spin" /> : <RefreshCw className="h-3 w-3" />}
            <span>轮换密钥</span>
          </button>
        </div>

        <div className="mt-3 flex flex-wrap items-center justify-between gap-2">
          <div className="inline-flex rounded-lg bg-black/[0.04] p-0.5 text-[11.5px]">
            {(
              [
                ['json', '通用 JSON'],
                ['claude-cli', 'Claude Code CLI'],
                ['codex-toml', 'Codex TOML'],
              ] as [SnippetFormat, string][]
            ).map(([id, label]) => (
              <button
                key={id}
                type="button"
                onClick={() => setSnippetFormat(id)}
                className={`rounded-md px-2.5 py-1 font-medium transition ${
                  snippetFormat === id
                    ? 'bg-white text-zinc-900 shadow-2xs'
                    : 'text-zinc-500 hover:text-zinc-800'
                }`}
              >
                {label}
              </button>
            ))}
          </div>
          <button
            type="button"
            onClick={() => void handleCopySnippet()}
            className="inline-flex min-w-[126px] items-center justify-center gap-1.5 rounded-lg bg-indigo-600 px-3 py-1.5 text-[11.5px] font-medium text-white transition hover:bg-indigo-500"
          >
            {copiedSnippet ? <Check className="h-3.5 w-3.5" /> : <Copy className="h-3.5 w-3.5" />}
            <span>{copiedSnippet ? '已复制' : '复制带密钥配置'}</span>
          </button>
        </div>

        <pre className="mt-2.5 overflow-x-auto rounded-xl border border-black/[0.06] bg-zinc-50/90 p-3 font-mono text-[11px] leading-relaxed text-zinc-600">
          {placeholderSnippet}
        </pre>
        <p className="mt-1.5 text-[11px] text-zinc-400">
          为降低泄露风险，明文密钥仅保存在系统钥匙串中且不在界面常驻显示；点击「复制带密钥配置」时由后端一次性写入剪贴板。
          {snippetFormat === 'claude-cli' ? ' 命令行包含密钥参数，执行后请注意清理本地 Shell 历史记录。' : ''}
        </p>
      </div>

      {/* 3. 账号级授权（默认全关） */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/85 p-4">
        <div className="flex items-center justify-between gap-2">
          <div>
            <div className="text-[13px] font-semibold text-zinc-900">账号级访问授权（Deny-by-Default）</div>
            <p className="mt-0.5 text-[11.5px] text-zinc-500">
              未勾选的邮箱账号对所有外部 Agent 完全不可见（列表、搜索、简报与草稿均无法触达）。
            </p>
          </div>
        </div>
        {accounts.length === 0 ? (
          <p className="mt-3 text-[12px] text-zinc-400">尚未添加任何邮箱账号。</p>
        ) : (
          <div className="mt-3 divide-y divide-black/[0.05]">
            {accounts.map((acc) => (
              <div key={acc.id} className="flex items-center justify-between gap-3 py-2.5">
                <div className="flex min-w-0 items-center gap-2.5">
                  <span className={`h-2.5 w-2.5 shrink-0 rounded-full ${acc.colorDot || 'bg-blue-500'}`} />
                  <div className="min-w-0">
                    <div className="truncate text-[12.5px] font-medium text-zinc-900">{acc.label}</div>
                    <div className="truncate text-[11.5px] text-zinc-500">{acc.email}</div>
                  </div>
                </div>
                <button
                  type="button"
                  role="switch"
                  disabled={togglingAccountId === acc.id}
                  onClick={() => void handleToggleAccountMCP(acc)}
                  aria-checked={acc.mcpAccessible}
                  aria-label={`允许 MCP 访问账号 ${acc.label}`}
                  className={`relative h-5 w-9 shrink-0 rounded-full transition disabled:opacity-50 ${
                    acc.mcpAccessible ? 'bg-indigo-600' : 'bg-zinc-300'
                  }`}
                >
                  <span
                    className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition-transform ${
                      acc.mcpAccessible ? 'translate-x-4' : 'translate-x-0'
                    }`}
                  />
                </button>
              </div>
            ))}
          </div>
        )}
      </div>

      {/* 4. 能力权限与隐私脱敏 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/85 p-4">
        <div className="flex items-center gap-2">
          <ShieldCheck className="h-4 w-4 text-emerald-600" />
          <span className="text-[13px] font-semibold text-zinc-900">能力权限与隐私护栏</span>
        </div>
        <div className="mt-2.5 divide-y divide-black/[0.05]">
          {(
            [
              {
                key: 'readEmails' as const,
                title: '读取邮件与今日简报',
                desc: '允许 search_messages、read_message、get_today_briefing 与相关只读资源。',
                value: config.permissions.readEmails,
                onToggle: () => handleTogglePermission('readEmails'),
              },
              {
                key: 'readAttachments' as const,
                title: '读取已下载的纯文本小附件（≤ 64KB）',
                desc: '默认关闭；仅限受控目录内的 .txt / .md / .json / .csv / .log 文本文件并经过脱敏。',
                value: config.permissions.readAttachments,
                onToggle: () => handleTogglePermission('readAttachments'),
              },
              {
                key: 'createDrafts' as const,
                title: '允许写入本地草稿（Draft-Only）',
                desc: '允许 create_draft 与 create_reply_draft 写入本地草稿箱，绝不自动同步或发送。',
                value: config.permissions.createDrafts,
                onToggle: () => handleTogglePermission('createDrafts'),
              },
              {
                key: 'blockSensitiveHR' as const,
                title: '双层拦截 HR / 薪资敏感邮件',
                desc: '结合 AI 敏感标记与本地薪资/绩效/离职词表拦截，阻断 Agent 读取敏感邮件。',
                value: config.permissions.blockSensitiveHR,
                onToggle: () => handleTogglePermission('blockSensitiveHR'),
              },
              {
                key: 'piiRedaction' as const,
                title: '本地 PII 预脱敏',
                desc: '返回前自动掩码手机号、身份证号、银行卡号（Luhn）、私钥、JSON 凭据与 API 密钥。',
                value: config.piiRedaction,
                onToggle: handleTogglePIIRedaction,
              },
            ]
          ).map((item) => (
            <div key={item.key} className="flex items-center justify-between gap-3 py-2.5">
              <div className="min-w-0">
                <div className="text-[12.5px] font-medium text-zinc-900">{item.title}</div>
                <div className="mt-0.5 text-[11.5px] text-zinc-500">{item.desc}</div>
              </div>
              <button
                type="button"
                role="switch"
                disabled={saving || rotating}
                onClick={item.onToggle}
                aria-checked={item.value}
                aria-label={item.title}
                className={`relative h-5 w-9 shrink-0 rounded-full transition disabled:opacity-50 ${
                  item.value ? 'bg-indigo-600' : 'bg-zinc-300'
                }`}
              >
                <span
                  className={`absolute top-0.5 left-0.5 h-4 w-4 rounded-full bg-white shadow-xs transition-transform ${
                    item.value ? 'translate-x-4' : 'translate-x-0'
                  }`}
                />
              </button>
            </div>
          ))}
        </div>
      </div>

      {/* 5. 本地审计日志 */}
      <div className="rounded-2xl border border-black/[0.06] bg-white/85 p-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <div className="text-[13px] font-semibold text-zinc-900">本地审计日志</div>
            <p className="mt-0.5 text-[11.5px] text-zinc-500">
              滚动保留最近 500 条调用记录（放行/拦截/异常），不记录邮件正文与明文密钥。
            </p>
          </div>
          <div className="flex items-center gap-1.5">
            <div className="inline-flex rounded-lg bg-black/[0.04] p-0.5 text-[11px]">
              {(
                [
                  ['all', '全部'],
                  ['allowed', '已放行'],
                  ['blocked', '已拦截'],
                ] as [AuditFilter, string][]
              ).map(([id, label]) => (
                <button
                  key={id}
                  type="button"
                  onClick={() => setAuditFilter(id)}
                  className={`rounded-md px-2 py-0.5 font-medium transition ${
                    auditFilter === id
                      ? 'bg-white text-zinc-900 shadow-2xs'
                      : 'text-zinc-500 hover:text-zinc-800'
                  }`}
                >
                  {label}
                </button>
              ))}
            </div>
            <button
              type="button"
              disabled={logsLoading}
              onClick={() => void loadLogs()}
              className="rounded-lg border border-black/[0.08] bg-white p-1.5 text-zinc-600 transition hover:bg-zinc-50 disabled:opacity-50"
              title="刷新日志"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${logsLoading ? 'animate-spin' : ''}`} />
            </button>
            <button
              type="button"
              onClick={() => void handleClearLogs()}
              className="rounded-lg border border-black/[0.08] bg-white p-1.5 text-zinc-600 transition hover:bg-rose-50 hover:text-rose-600"
              title="清空日志"
            >
              <Trash2 className="h-3.5 w-3.5" />
            </button>
          </div>
        </div>

        {filteredLogs.length === 0 ? (
          <div className="mt-3 rounded-xl bg-zinc-50 py-6 text-center text-[12px] text-zinc-400">
            暂无匹配的 MCP 调用记录
          </div>
        ) : (
          <div className="mt-3 max-h-60 overflow-y-auto rounded-xl border border-black/[0.05]">
            <table className="w-full text-left text-[11.5px]">
              <thead className="sticky top-0 bg-zinc-50/95 text-zinc-500">
                <tr>
                  <th className="px-2.5 py-1.5 font-medium">时间</th>
                  <th className="px-2.5 py-1.5 font-medium">客户端</th>
                  <th className="px-2.5 py-1.5 font-medium">调用</th>
                  <th className="px-2.5 py-1.5 font-medium">目标/原因</th>
                  <th className="px-2.5 py-1.5 font-medium text-right">耗时</th>
                  <th className="px-2.5 py-1.5 font-medium text-right">状态</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-black/[0.04]">
                {filteredLogs.map((log) => (
                  <tr key={log.id} className="hover:bg-black/[0.015]">
                    <td className="whitespace-nowrap px-2.5 py-1.5 tabular-nums text-zinc-400">
                      {formatAuditTime(log.createdAt)}
                    </td>
                    <td className="max-w-[110px] truncate px-2.5 py-1.5 text-zinc-700">
                      {log.clientName || 'unknown'}
                    </td>
                    <td className="whitespace-nowrap px-2.5 py-1.5 font-mono text-[11px] text-zinc-700">
                      {log.toolName || log.method}
                    </td>
                    <td className="max-w-[200px] truncate px-2.5 py-1.5 text-zinc-500" title={[log.targetSummary, log.reason].filter(Boolean).join(' · ')}>
                      {[log.targetSummary, log.reason].filter(Boolean).join(' · ') || '—'}
                    </td>
                    <td className="whitespace-nowrap px-2.5 py-1.5 text-right tabular-nums text-zinc-400">
                      {log.latencyMs}ms
                    </td>
                    <td className="whitespace-nowrap px-2.5 py-1.5 text-right">
                      <span
                        className={`rounded-full px-1.5 py-0.5 text-[10px] font-medium ${
                          log.status === 'allowed'
                            ? 'bg-emerald-500/10 text-emerald-700'
                            : log.status === 'blocked'
                              ? 'bg-amber-500/12 text-amber-700'
                              : 'bg-rose-500/10 text-rose-700'
                        }`}
                      >
                        {log.status === 'allowed' ? '放行' : log.status === 'blocked' ? '拦截' : '错误'}
                      </span>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  );
};
