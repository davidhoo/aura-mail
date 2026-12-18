import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  applyPendingRecipientPatches,
  patchSummaryRecipients,
  pruneObsoleteRecipientPatches,
  recipientAddress,
  recipientHint,
  toMinimalRecipientPatch,
} from './recipientAddress.ts';

test('正文可用但地址补拉失败时，不能提示服务器未提供邮箱', () => {
  assert.equal(recipientHint(true, null, null), '正在获取邮箱地址');
  assert.equal(recipientHint(false, '离线', null), '暂时无法获取邮箱地址');
  assert.equal(recipientHint(false, null, { recipientWarning: '超时' }), '暂时无法获取邮箱地址');
  assert.equal(recipientHint(false, null, {}), '未提供邮箱地址');
});

test('前后端一致校验收件人邮箱：拒绝双 @、空本地部/域名、EX 路由与未剥离非法前缀', () => {
  assert.equal(recipientAddress('  one@example.test  '), 'one@example.test');
  assert.equal(recipientAddress('  smtp:one@example.test  '), 'one@example.test');
  assert.equal(recipientAddress('EX:/o=Test/cn=Entry'), '');
  assert.equal(recipientAddress('EX:one@example.test'), '');
  assert.equal(recipientAddress('/O=Test/cn=one@example.test'), '');
  assert.equal(recipientAddress('a@b@c.test'), '');
  assert.equal(recipientAddress('@example.test'), '');
  assert.equal(recipientAddress('user@'), '');
  assert.equal(recipientAddress('user\u00a0name@example.test'), '');
  assert.equal(recipientAddress('user@ex\u3000ample.test'), '');
  assert.equal(recipientAddress('user\u0085@example.test'), '');
  assert.equal(recipientAddress('\u0085one@example.test'), '');
  assert.equal(recipientAddress('one\ufeff@example.test'), '');
  assert.equal(recipientAddress('\ufeffone@example.test'), '');
  assert.equal(recipientAddress('\u00a0one@example.test\u00a0'), 'one@example.test');
  assert.equal(recipientAddress(''), '');
});

test('仅按后端确认副本 ID 逐项更新摘要，并在重名/重排/短列表/冲突时保持原样', () => {
  const baseMsg = {
    id: 'msg-inbox-1',
    accountId: 'acc-1',
    folderId: 'f-inbox',
    remoteId: 'r-inbox',
    internetMessageId: 'shared-mid@example.org',
    subject: '同步测试',
    senderName: 'Sender A',
    senderEmail: 'sender@example.test',
    to: [
      { name: 'Recipient A', email: '' },
      { name: 'Dist List', email: '' },
    ],
    receivedAt: 1000,
    isRead: false,
    hasAttachments: false,
    localStarred: false,
    localArchived: false,
    bodyCached: false,
  };

  // 未列入 syncedSiblingIds 时即使 Message-ID 相同也不得改写
  const unconfirmed = patchSummaryRecipients(baseMsg, {
    id: 'msg-sub-1',
    to: [
      { name: 'Recipient A', email: 'one@example.test' },
      { name: 'Dist List', email: '' },
    ],
    cc: [{ name: 'Cc User A', email: 'cc@example.test' }],
  });
  assert.equal(unconfirmed, baseMsg);

  // 列入 syncedSiblingIds 且顺序/长度一致时逐项补齐，保留未解析条目且不误标 bodyCached
  const confirmed = patchSummaryRecipients(baseMsg, {
    id: 'msg-sub-1',
    syncedSiblingIds: ['msg-inbox-1'],
    to: [
      { name: 'Recipient A', email: 'one@example.test' },
      { name: 'Dist List', email: '' },
    ],
    cc: [{ name: 'Cc User A', email: 'cc@example.test' }],
  });
  assert.equal(confirmed.bodyCached, false);
  assert.equal(confirmed.to.length, 2);
  assert.equal(confirmed.to[0]?.email, 'one@example.test');
  assert.equal(confirmed.to[1]?.name, 'Dist List');
  assert.equal(confirmed.cc?.[0]?.email, 'cc@example.test');

  // 短列表不得裁减原条目
  const shortKept = patchSummaryRecipients(baseMsg, {
    id: 'msg-sub-1',
    syncedSiblingIds: ['msg-inbox-1'],
    to: [{ name: 'Recipient A', email: 'one@example.test' }],
  });
  assert.equal(shortKept, baseMsg);

  // 重排列表不得按姓名猜测
  const reorderedMsg = {
    ...baseMsg,
    to: [
      { name: 'Recipient A', email: '' },
      { name: 'Recipient B', email: '' },
    ],
  };
  const reorderedKept = patchSummaryRecipients(reorderedMsg, {
    id: 'msg-sub-1',
    syncedSiblingIds: ['msg-inbox-1'],
    to: [
      { name: 'Recipient B', email: 'b@example.test' },
      { name: 'Recipient A', email: 'a@example.test' },
    ],
  });
  assert.equal(reorderedKept, reorderedMsg);

  // 重名列表不得按姓名猜测
  const dupMsg = {
    ...baseMsg,
    to: [
      { name: 'Dup User', email: '' },
      { name: 'Dup User', email: '' },
    ],
  };
  const dupKept = patchSummaryRecipients(dupMsg, {
    id: 'msg-sub-1',
    syncedSiblingIds: ['msg-inbox-1'],
    to: [
      { name: 'Dup User', email: 'd1@example.test' },
      { name: 'Dup User', email: 'd2@example.test' },
    ],
  });
  assert.equal(dupKept, dupMsg);

  // 邮箱冲突不得覆盖已有有效地址
  const conflictMsg = {
    ...baseMsg,
    to: [{ name: 'Recipient A', email: 'keep@example.test' }],
  };
  const conflictKept = patchSummaryRecipients(conflictMsg, {
    id: 'msg-sub-1',
    syncedSiblingIds: ['msg-inbox-1'],
    to: [{ name: 'Recipient A', email: 'other@example.test' }],
  });
  assert.equal(conflictKept, conflictMsg);

  // 仅显示名列存在冲突时，同样拒绝整组跨副本传播（不得单独写入 Cc）
  const nameConflictMsg = {
    ...baseMsg,
    to: [
      { name: 'Recipient A', email: '' },
      { name: 'Recipient B', email: '' },
    ],
    cc: [{ name: 'Cc User', email: '' }],
  };
  const blockedByToNameConflict = patchSummaryRecipients(nameConflictMsg, {
    id: 'msg-sub-1',
    syncedSiblingIds: ['msg-inbox-1'],
    to: [{ name: 'Someone Else', email: '' }],
    cc: [{ name: 'Cc User', email: 'cc@example.test' }],
  });
  assert.equal(blockedByToNameConflict, nameConflictMsg);
});

test('列表/今日聚焦旧快照晚到时，按版本合并飞行期间已回填的收件人补丁', () => {
  const staleInboxSummary = {
    id: 'msg-inbox-1',
    accountId: 'acc-1',
    folderId: 'f-inbox',
    remoteId: 'r-inbox',
    subject: '同步测试',
    senderName: 'Sender A',
    senderEmail: 'sender@example.test',
    to: [{ name: 'Recipient A', email: '' }],
    receivedAt: 1000,
    isRead: false,
    hasAttachments: false,
    localStarred: false,
    localArchived: false,
    bodyCached: false,
  };
  const patches = [
    {
      version: 1,
      detail: {
        id: 'msg-older',
        to: [{ name: 'Other', email: 'other@example.test' }],
      },
    },
    {
      version: 2,
      detail: {
        id: 'msg-sub-1',
        syncedSiblingIds: ['msg-inbox-1'],
        to: [{ name: 'Recipient A', email: 'one@example.test' }],
        cc: [{ name: 'Cc User A', email: 'cc@example.test' }],
      },
    },
  ];
  const merged = applyPendingRecipientPatches(staleInboxSummary, patches, 1);
  assert.equal(merged.to[0]?.email, 'one@example.test');
  assert.equal(merged.cc?.[0]?.email, 'cc@example.test');
});

test('精简补丁裁剪与在途快照淘汰机制：不保存正文并保留慢快照所需全部补丁', () => {
  const heavyDetail = {
    id: 'msg-1',
    to: [{ name: 'Recipient A', email: 'smtp:a@example.test' }],
    cc: [{ name: 'Cc A', email: 'invalid' }],
    recipientWarning: '部分超时',
    syncedSiblingIds: ['msg-2'],
    bodyHtml: '<p>huge html</p>',
    bodyText: 'huge text',
    attachments: [{ id: 'att-1' }],
  } as unknown as Parameters<typeof toMinimalRecipientPatch>[0];

  const minimal = toMinimalRecipientPatch(heavyDetail);
  assert.deepEqual(Object.keys(minimal).sort(), [
    'cc',
    'id',
    'recipientWarning',
    'syncedSiblingIds',
    'to',
  ]);
  assert.equal(minimal.to?.[0]?.email, 'a@example.test');
  assert.equal(minimal.cc?.[0]?.email, '');
  assert.equal(minimal.recipientWarning, '部分超时');

  // 即使在途期间积累超过 50 条补丁，只要 version > 较老的在途快照起始版本 5，就全部保留
  const manyPatches = Array.from({ length: 65 }, (_, idx) => ({
    version: idx + 1,
    detail: {
      id: `msg-${idx + 1}`,
      to: [{ name: 'Recipient', email: `r${idx + 1}@example.test` }],
    },
  }));
  const retainedForSlowSnapshot = pruneObsoleteRecipientPatches(manyPatches, [5, 40]);
  assert.equal(retainedForSlowSnapshot.length, 60);
  assert.equal(retainedForSlowSnapshot[0]?.version, 6);

  // 慢快照完成后仅剩起始版本 40 的快照，只保留 > 40 的补丁；全部完成后清空
  const afterSlowDone = pruneObsoleteRecipientPatches(retainedForSlowSnapshot, [40]);
  assert.equal(afterSlowDone.length, 25);
  assert.equal(afterSlowDone[0]?.version, 41);
  assert.deepEqual(pruneObsoleteRecipientPatches(afterSlowDone, []), []);
});
