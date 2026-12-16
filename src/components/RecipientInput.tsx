import React, { useEffect, useRef, useState } from 'react';
import { Building2, Clock, X } from 'lucide-react';
import {
  ContactSuggestion,
  formatRecipientEntry,
  mailClient,
  parseRecipientEntries,
  RecipientEntry,
} from '../services/mailClient';
import { CLOSE_FLOATING_EVENT, Portal, useAnchoredLayerStyle } from './FloatingLayer';

interface RecipientInputProps {
  label: string;
  accountId: string;
  value: string;
  placeholder: string;
  onChange: (nextValue: string) => void;
  rightSlot?: React.ReactNode;
}

/**
 * 药丸式收件人自动补全组件：
 * - 实时联想本地历史联系人 + 公司 Exchange/Graph 通讯录
 * - 支持键盘 ↑/↓/Enter/Tab 选人、Backspace 退格删药丸、逗号/分号批量粘贴
 */
export const RecipientInput: React.FC<RecipientInputProps> = ({
  label,
  accountId,
  value,
  placeholder,
  onChange,
  rightSlot,
}) => {
  const [inputText, setInputText] = useState('');
  const [suggestions, setSuggestions] = useState<ContactSuggestion[]>([]);
  const [dropdownOpen, setDropdownOpen] = useState(false);
  const [activeIndex, setActiveIndex] = useState(0);
  const containerRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLInputElement | null>(null);
  // 下拉建议已通过 Portal 挂到顶层浮层容器，需要单独判断点击是否落在建议面板内
  const dropdownRef = useRef<HTMLDivElement | null>(null);

  const chips = parseRecipientEntries(value);

  useEffect(() => {
    const q = inputText.trim();
    if (!dropdownOpen) return;
    const timer = window.setTimeout(() => {
      void mailClient
        .suggestContacts(accountId, q)
        .then((list) => {
          const existing = new Set(chips.map((c) => c.email.toLowerCase()));
          const filtered = list.filter((s) => !existing.has(s.email.toLowerCase()));
          setSuggestions(filtered);
          setActiveIndex(0);
        })
        .catch(() => setSuggestions([]));
    }, q.length >= 2 ? 180 : 60);
    return () => window.clearTimeout(timer);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [accountId, inputText, dropdownOpen, value]);

  useEffect(() => {
    const onOutside = (e: MouseEvent) => {
      const target = e.target as Node;
      const insideAnchor = Boolean(containerRef.current?.contains(target));
      const insideDropdown = Boolean(dropdownRef.current?.contains(target));
      if (!insideAnchor && !insideDropdown) {
        setDropdownOpen(false);
      }
    };
    // 正文 iframe 内点击/右键等需要统一关闭浮层的场景
    const closeAll = () => setDropdownOpen(false);
    window.addEventListener('mousedown', onOutside);
    window.addEventListener(CLOSE_FLOATING_EVENT, closeAll);
    return () => {
      window.removeEventListener('mousedown', onOutside);
      window.removeEventListener(CLOSE_FLOATING_EVENT, closeAll);
    };
  }, []);

  const commitEntries = (entries: RecipientEntry[]) => {
    if (entries.length === 0) return;
    const map = new Map<string, RecipientEntry>();
    for (const c of chips) {
      map.set(c.email.toLowerCase(), c);
    }
    for (const entry of entries) {
      const key = entry.email.toLowerCase();
      const prev = map.get(key);
      if (!prev || (!prev.name && entry.name)) {
        map.set(key, entry);
      }
    }
    onChange(Array.from(map.values()).map(formatRecipientEntry).join(', '));
    setInputText('');
    setSuggestions([]);
  };

  const commitAddresses = (raw: string) => {
    commitEntries(parseRecipientEntries(raw));
  };

  const removeChip = (email: string) => {
    const next = chips.filter((c) => c.email.toLowerCase() !== email.toLowerCase());
    onChange(next.map(formatRecipientEntry).join(', '));
  };

  const handleSelectSuggestion = (item: ContactSuggestion) => {
    commitEntries([{ name: item.name, email: item.email }]);
    inputRef.current?.focus();
  };

  const handleKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'ArrowDown' && suggestions.length > 0) {
      e.preventDefault();
      setActiveIndex((i) => (i + 1) % suggestions.length);
      return;
    }
    if (e.key === 'ArrowUp' && suggestions.length > 0) {
      e.preventDefault();
      setActiveIndex((i) => (i - 1 + suggestions.length) % suggestions.length);
      return;
    }
    if (e.key === 'Enter' || e.key === 'Tab') {
      if (dropdownOpen && suggestions.length > 0 && inputText.trim().length > 0) {
        e.preventDefault();
        handleSelectSuggestion(suggestions[activeIndex] ?? suggestions[0]);
        return;
      }
      if (inputText.trim()) {
        e.preventDefault();
        commitAddresses(inputText);
        return;
      }
    }
    if (e.key === ',' || e.key === ';' || e.key === '，') {
      if (inputText.trim()) {
        e.preventDefault();
        commitAddresses(inputText);
      }
      return;
    }
    if (e.key === 'Backspace' && !inputText && chips.length > 0) {
      removeChip(chips[chips.length - 1].email);
      return;
    }
    if (e.key === 'Escape' && dropdownOpen) {
      e.stopPropagation();
      setDropdownOpen(false);
    }
  };

  const dropdownStyle = useAnchoredLayerStyle(dropdownOpen && suggestions.length > 0, containerRef, {
    offset: 4,
    maxHeight: 220,
  });

  return (
    <div ref={containerRef} className="relative">
      <div
        onClick={() => inputRef.current?.focus()}
        className="flex min-h-[38px] flex-wrap items-center gap-1.5 rounded-xl border border-black/[0.07] bg-white px-3 py-1.5 text-[12.5px] focus-within:border-blue-400"
      >
        <span className="shrink-0 text-[12px] text-zinc-400">{label}</span>

        {chips.map((chip) => (
          <span
            key={chip.email}
            title={chip.name ? `${chip.name} <${chip.email}>` : chip.email}
            className="inline-flex max-w-[280px] items-center gap-1 rounded-lg bg-blue-500/10 px-2 py-0.5 text-[12px] text-blue-900"
          >
            {chip.name ? (
              <>
                <span className="shrink-0 font-medium">{chip.name}</span>
                <span className="truncate text-[11px] tracking-[-0.005em] text-blue-700/70">
                  {chip.email}
                </span>
              </>
            ) : (
              <span className="truncate font-medium">{chip.email}</span>
            )}
            <button
              type="button"
              onClick={(e) => {
                e.stopPropagation();
                removeChip(chip.email);
              }}
              className="shrink-0 rounded p-0.5 text-blue-600/70 hover:bg-blue-500/15 hover:text-blue-900"
            >
              <X className="h-2.5 w-2.5" />
            </button>
          </span>
        ))}

        <input
          ref={inputRef}
          type="text"
          inputMode="email"
          autoComplete="off"
          autoCorrect="off"
          autoCapitalize="none"
          spellCheck={false}
          value={inputText}
          onFocus={() => setDropdownOpen(true)}
          onBlur={() => {
            if (inputText.trim()) {
              commitAddresses(inputText);
            }
          }}
          onChange={(e) => {
            setInputText(e.target.value);
            setDropdownOpen(true);
          }}
          onPaste={(e) => {
            const pasted = e.clipboardData.getData('text');
            if (/[,，;\n]/.test(pasted)) {
              e.preventDefault();
              commitAddresses(pasted);
            }
          }}
          onKeyDown={handleKeyDown}
          placeholder={chips.length === 0 ? placeholder : ''}
          className="min-w-[120px] flex-1 bg-transparent py-0.5 text-[12.5px] text-zinc-900 placeholder:text-zinc-400 focus:outline-none"
        />

        {rightSlot}
      </div>

      {/* 自动补全候选下拉：Portal 挂到顶层容器，避免被撰写弹窗的滚动容器裁剪或被模态框遮挡 */}
      {dropdownOpen && suggestions.length > 0 && dropdownStyle && (
        <Portal>
          <div
            ref={dropdownRef}
            style={dropdownStyle}
            className="glass-capsule overflow-y-auto rounded-xl border border-black/[0.08] p-1 shadow-lg"
          >
            {suggestions.map((item, idx) => (
            <button
              key={item.email}
              type="button"
              onMouseDown={(e) => {
                e.preventDefault();
                handleSelectSuggestion(item);
              }}
              className={`flex w-full items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-left text-[12px] transition ${
                idx === activeIndex
                  ? 'bg-blue-500/12 text-blue-900'
                  : 'text-zinc-700 hover:bg-black/[0.04]'
              }`}
            >
              <div className="min-w-0 flex-1">
                <div className="truncate font-medium text-zinc-900">{item.name}</div>
                <div className="truncate text-[11.5px] tracking-[-0.005em] text-zinc-500">
                  {item.email}
                </div>
              </div>
              <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-black/[0.04] px-2 py-0.5 text-[10px] text-zinc-500">
                {item.source === 'directory' ? (
                  <>
                    <Building2 className="h-2.5 w-2.5 text-blue-500" />
                    <span>公司通讯录</span>
                  </>
                ) : (
                  <>
                    <Clock className="h-2.5 w-2.5 text-zinc-400" />
                    <span>近期往来</span>
                  </>
                )}
              </span>
              </button>
            ))}
          </div>
        </Portal>
      )}
    </div>
  );
};
