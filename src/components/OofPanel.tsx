import React, { useState } from 'react';
import { ChevronDown, ChevronRight, Loader2, Plane } from 'lucide-react';
import { Account, mailClient, OofSettings } from '../services/mailClient';

function toLocalInput(ms: number): string {
  if (!ms) return '';
  const d = new Date(ms);
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

const STATE_LABELS: { key: OofSettings['state']; label: string }[] = [
  { key: 'disabled', label: '关闭' },
  { key: 'enabled', label: '一直开启' },
  { key: 'scheduled', label: '按时间段' },
];

/** Exchange 外出自动回复（OOF）设置面板：按需从服务器读取，保存后同步回服务器。 */
export const OofPanel: React.FC<{ acc: Account; onToast: (msg: string) => void }> = ({
  acc,
  onToast,
}) => {
  const [open, setOpen] = useState(false);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [cfg, setCfg] = useState<OofSettings | null>(null);

  // Graph 与 IMAP 账号没有可用的外出自动回复接口
  if (acc.provider === 'exchange-graph' || acc.provider === 'imap') return null;

  const load = async () => {
    setLoading(true);
    setError(null);
    try {
      setCfg(await mailClient.getOofSettings(acc.id));
    } catch (err) {
      setError(err instanceof Error ? err.message : '读取外出自动回复失败');
    } finally {
      setLoading(false);
    }
  };

  const toggleOpen = () => {
    const next = !open;
    setOpen(next);
    if (next && !cfg) void load();
  };

  const save = async () => {
    if (!cfg) return;
    setSaving(true);
    setError(null);
    try {
      await mailClient.setOofSettings(acc.id, cfg);
      onToast('外出自动回复已同步到 Exchange 服务器');
    } catch (err) {
      setError(err instanceof Error ? err.message : '保存失败');
    } finally {
      setSaving(false);
    }
  };

  const patch = (p: Partial<OofSettings>) => setCfg((prev) => (prev ? { ...prev, ...p } : prev));
  const now = Date.now();

  return (
    <div className="rounded-xl border border-black/[0.06] bg-white/70">
      <button
        type="button"
        onClick={toggleOpen}
        className="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-[12px] font-medium text-zinc-800 transition hover:bg-zinc-50/70"
      >
        <span className="inline-flex items-center gap-1.5">
          <Plane className="h-3.5 w-3.5 text-blue-600" />
          外出自动回复（与 Outlook / OWA 同步）
        </span>
        <span className="flex items-center gap-1 text-[11px] font-normal text-zinc-400">
          {open ? (
            <>
              <span>收起</span>
              <ChevronDown className="h-3.5 w-3.5" />
            </>
          ) : (
            <>
              <span>展开</span>
              <ChevronRight className="h-3.5 w-3.5" />
            </>
          )}
        </span>
      </button>

      {open && (
        <div className="space-y-2.5 border-t border-black/[0.05] px-3 py-3">
          {loading && (
            <div className="flex items-center gap-1.5 text-[11.5px] text-zinc-500">
              <Loader2 className="h-3.5 w-3.5 animate-spin" /> 正在从服务器读取…
            </div>
          )}
          {error && (
            <div className="rounded-lg bg-rose-50 px-2.5 py-1.5 text-[11.5px] text-rose-700">
              {error}
            </div>
          )}
          {cfg && (
            <>
              <div className="inline-flex rounded-lg bg-black/[0.05] p-0.5">
                {STATE_LABELS.map((s) => (
                  <button
                    key={s.key}
                    type="button"
                    onClick={() =>
                      patch(
                        s.key === 'scheduled' && !cfg.startTime
                          ? { state: s.key, startTime: now, endTime: now + 7 * 86400000 }
                          : { state: s.key }
                      )
                    }
                    className={`rounded-md px-2.5 py-1 text-[11.5px] transition ${
                      cfg.state === s.key
                        ? 'bg-white font-medium text-zinc-900 shadow-xs'
                        : 'text-zinc-500 hover:text-zinc-800'
                    }`}
                  >
                    {s.label}
                  </button>
                ))}
              </div>

              {cfg.state === 'scheduled' && (
                <div className="flex flex-wrap items-center gap-2 text-[11.5px] text-zinc-600">
                  <input
                    type="datetime-local"
                    value={toLocalInput(cfg.startTime)}
                    onChange={(e) => patch({ startTime: new Date(e.target.value).getTime() })}
                    className="rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2 py-1"
                  />
                  <span>至</span>
                  <input
                    type="datetime-local"
                    value={toLocalInput(cfg.endTime)}
                    onChange={(e) => patch({ endTime: new Date(e.target.value).getTime() })}
                    className="rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2 py-1"
                  />
                </div>
              )}

              {cfg.state !== 'disabled' && (
                <>
                  <label className="block">
                    <span className="mb-1 block text-[11px] font-medium text-zinc-500">
                      对组织内同事的回复
                    </span>
                    <textarea
                      value={cfg.internalReply}
                      onChange={(e) => patch({ internalReply: e.target.value })}
                      rows={3}
                      className="w-full resize-none rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:bg-white focus:outline-none"
                    />
                  </label>
                  <label className="flex items-center gap-2 text-[11.5px] text-zinc-700">
                    <input
                      type="checkbox"
                      checked={cfg.externalOn}
                      onChange={(e) => patch({ externalOn: e.target.checked })}
                    />
                    同时回复组织外发件人
                    {cfg.externalOn && (
                      <select
                        value={cfg.externalAll ? 'all' : 'known'}
                        onChange={(e) => patch({ externalAll: e.target.value === 'all' })}
                        className="rounded-md border border-black/[0.08] bg-white px-1.5 py-0.5 text-[11px]"
                      >
                        <option value="known">仅通讯录联系人</option>
                        <option value="all">所有外部发件人</option>
                      </select>
                    )}
                  </label>
                  {cfg.externalOn && (
                    <textarea
                      value={cfg.externalReply}
                      onChange={(e) => patch({ externalReply: e.target.value })}
                      rows={3}
                      placeholder="对外部发件人的回复内容"
                      className="w-full resize-none rounded-lg border border-black/[0.08] bg-zinc-50/70 px-2.5 py-1.5 text-[12px] focus:border-blue-400 focus:bg-white focus:outline-none"
                    />
                  )}
                </>
              )}

              <div className="flex items-center justify-end gap-2">
                {acc.readOnlyMode && (
                  <span className="text-[11px] text-amber-700">只读保护开启中，需先关闭才能保存</span>
                )}
                <button
                  type="button"
                  disabled={saving || acc.readOnlyMode}
                  onClick={() => void save()}
                  className="inline-flex items-center gap-1 rounded-lg bg-zinc-900 px-3 py-1.5 text-[11.5px] font-medium text-white transition hover:bg-zinc-700 disabled:opacity-40"
                >
                  {saving && <Loader2 className="h-3 w-3 animate-spin" />}
                  保存并同步
                </button>
              </div>
            </>
          )}
        </div>
      )}
    </div>
  );
};
