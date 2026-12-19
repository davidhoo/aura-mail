import assert from 'node:assert/strict';
import test from 'node:test';
import {
  actionTypeMeta,
  formatRelativeSyncTime,
  overviewSourceMeta,
  priorityDotColorClass,
  shouldHideMenuBarOnKey,
} from './menubarHelpers.ts';

test('formatRelativeSyncTime 格式化各时间区间', () => {
  const now = 1_700_000_000_000;
  assert.equal(formatRelativeSyncTime(0, now), '尚未同步');
  assert.equal(formatRelativeSyncTime(now - 5_000, now), '刚刚同步');
  assert.equal(formatRelativeSyncTime(now - 42_000, now), '42 秒前同步');
  assert.equal(formatRelativeSyncTime(now - 5 * 60_000, now), '5 分钟前同步');
  assert.equal(formatRelativeSyncTime(now - 3 * 3_600_000, now), '3 小时前同步');
  assert.equal(formatRelativeSyncTime(now - 2 * 86_400_000, now), '2 天前同步');
});

test('overviewSourceMeta 正确区分 AI、降级与空态标签', () => {
  assert.deepEqual(overviewSourceMeta('ai', false), { label: 'AI 概览', tone: 'ai' });
  assert.deepEqual(overviewSourceMeta('fallback', true), { label: '待更新 · 规则概览', tone: 'fallback' });
  assert.deepEqual(overviewSourceMeta('fallback', false), { label: '规则概览', tone: 'fallback' });
  assert.deepEqual(overviewSourceMeta('empty', false), { label: '实时状态', tone: 'empty' });
});

test('actionTypeMeta 严格映射到 Draft-Only 主窗口动作', () => {
  assert.equal(actionTypeMeta('reply').mainWindowAction, 'reply-message');
  assert.equal(actionTypeMeta('followup').mainWindowAction, 'followup-message');
  assert.equal(actionTypeMeta('review').mainWindowAction, 'open-message');
  assert.equal(actionTypeMeta('archive_noise').mainWindowAction, 'archive_noise');
  assert.equal(actionTypeMeta('unknown').mainWindowAction, 'open-message');
});

test('priorityDotColorClass 与 Escape 隐藏判定', () => {
  assert.equal(priorityDotColorClass('high'), 'bg-rose-500');
  assert.equal(priorityDotColorClass('medium'), 'bg-blue-500');
  assert.equal(priorityDotColorClass('low'), 'bg-zinc-400');
  assert.equal(shouldHideMenuBarOnKey('Escape'), true);
  assert.equal(shouldHideMenuBarOnKey('Enter'), false);
});
