import assert from 'node:assert/strict';
import test from 'node:test';
import {
  canUseGlobalOverviewInToday,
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

test('shouldExitTodayReadingOnEscape 尊重弹窗、勾选与搜索优先级', () => {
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
