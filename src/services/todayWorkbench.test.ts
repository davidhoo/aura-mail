import assert from 'node:assert/strict';
import test from 'node:test';
import {
  canUseGlobalOverviewInToday,
  resolveTodayHeroMode,
  resolveTodayNextActionKind,
  shouldExitTodayReadingOnEscape,
  shouldUseWideTodayWorkbench,
} from './todayWorkbench.ts';

test('shouldUseWideTodayWorkbench 仅在今日聚焦、非搜索且未选邮件时返回 true', () => {
  assert.equal(
    shouldUseWideTodayWorkbench({ activeView: 'today', searchActive: false, selectedMessageId: null }),
    true
  );
  assert.equal(
    shouldUseWideTodayWorkbench({ activeView: 'today', searchActive: false, selectedMessageId: 'm-1' }),
    false
  );
  assert.equal(
    shouldUseWideTodayWorkbench({ activeView: 'today', searchActive: true, selectedMessageId: null }),
    false
  );
  assert.equal(
    shouldUseWideTodayWorkbench({ activeView: 'inbox', searchActive: false, selectedMessageId: null }),
    false
  );
});

test('canUseGlobalOverviewInToday 仅允许全部账号视图复用全局概览', () => {
  assert.equal(canUseGlobalOverviewInToday('all'), true);
  assert.equal(canUseGlobalOverviewInToday('acc-1'), false);
  assert.equal(canUseGlobalOverviewInToday(''), false);
});

test('resolveTodayHeroMode 显式区分全部账号加载态与单账号态', () => {
  assert.equal(resolveTodayHeroMode('all', true), 'global-ready');
  assert.equal(resolveTodayHeroMode('all', false), 'global-loading');
  assert.equal(resolveTodayHeroMode('acc-1', false), 'single-account');
  assert.equal(resolveTodayHeroMode('acc-1', true), 'single-account');
});

test('resolveTodayNextActionKind 在 followup 未命中时保守降级为 open_message', () => {
  assert.equal(
    resolveTodayNextActionKind({ actionType: 'archive_noise', hasMessageId: false, hasMatchedWaitingItem: false }),
    'archive_noise'
  );
  assert.equal(
    resolveTodayNextActionKind({ actionType: 'followup', hasMessageId: true, hasMatchedWaitingItem: true }),
    'compose_followup'
  );
  assert.equal(
    resolveTodayNextActionKind({ actionType: 'followup', hasMessageId: true, hasMatchedWaitingItem: false }),
    'open_message'
  );
  assert.equal(
    resolveTodayNextActionKind({ actionType: 'reply', hasMessageId: true, hasMatchedWaitingItem: false }),
    'draft_reply'
  );
  assert.equal(
    resolveTodayNextActionKind({ actionType: 'review', hasMessageId: true, hasMatchedWaitingItem: false }),
    'open_message'
  );
  assert.equal(
    resolveTodayNextActionKind({ actionType: 'reply', hasMessageId: false, hasMatchedWaitingItem: false }),
    'noop'
  );
});

test('shouldExitTodayReadingOnEscape 尊重弹窗、勾选、搜索与局部消费优先级', () => {
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'today',
      searchActive: false,
      selectedMessageId: 'm-1',
      hasBlockingOverlay: false,
      checkedCount: 0,
      hasSearchQuery: false,
    }),
    true
  );
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'today',
      searchActive: false,
      selectedMessageId: 'm-1',
      hasBlockingOverlay: false,
      checkedCount: 0,
      hasSearchQuery: false,
      defaultPrevented: true,
    }),
    false
  );
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'today',
      searchActive: false,
      selectedMessageId: null,
      hasBlockingOverlay: false,
      checkedCount: 0,
      hasSearchQuery: false,
    }),
    false
  );
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'today',
      searchActive: false,
      selectedMessageId: 'm-1',
      hasBlockingOverlay: true,
      checkedCount: 0,
      hasSearchQuery: false,
    }),
    false
  );
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'today',
      searchActive: false,
      selectedMessageId: 'm-1',
      hasBlockingOverlay: false,
      checkedCount: 2,
      hasSearchQuery: false,
    }),
    false
  );
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'today',
      searchActive: false,
      selectedMessageId: 'm-1',
      hasBlockingOverlay: false,
      checkedCount: 0,
      hasSearchQuery: true,
    }),
    false
  );
  assert.equal(
    shouldExitTodayReadingOnEscape({
      activeView: 'inbox',
      searchActive: false,
      selectedMessageId: 'm-1',
      hasBlockingOverlay: false,
      checkedCount: 0,
      hasSearchQuery: false,
    }),
    false
  );
});
