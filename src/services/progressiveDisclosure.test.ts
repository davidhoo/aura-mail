import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import {
  ATTACHMENT_FOLD_LIMIT,
  accountStatusBadge,
  aiSummaryMetaText,
  attachmentToggleLabel,
  computeInboxUnreadBadge,
  createReadCommitTracker,
  folderOwnUnreadBadge,
  folderTreeContainsId,
  followUpToggleLabel,
  hasExpandableAiDetails,
  isCommonSystemFolder,
  shouldAutoExpandFollowUps,
  shouldMarkReadOnOpen,
  splitFolderRoots,
  todayTriageBarState,
  visibleAttachmentCount,
  visibleFollowUpCount,
} from './progressiveDisclosure.ts';

describe('AI 摘要卡默认态与展开态', () => {
  it('没有可展开内容时不显示详情按钮', () => {
    assert.equal(hasExpandableAiDetails({}, true), false);
    assert.equal(
      hasExpandableAiDetails(
        { extractedAction: { label: '回复确认', detail: '简短说明' } },
        true
      ),
      false
    );
    assert.equal(hasExpandableAiDetails(null, true), false);
  });

  it('存在要点、一键拟稿、较长行动说明或元数据时显示详情按钮', () => {
    assert.equal(hasExpandableAiDetails({ summaryPoints: ['要点一'] }, false), true);
    assert.equal(hasExpandableAiDetails({ intentReplies: [{ id: '1' }] }, true), true);
    // 没有正文 detail 时不会渲染一键拟稿按钮，不应因此显示详情
    assert.equal(hasExpandableAiDetails({ intentReplies: [{ id: '1' }] }, false), false);
    assert.equal(
      hasExpandableAiDetails(
        { extractedAction: { detail: '这是一段明显超过一行展示长度的建议行动说明，需要在「详情」展开后才能完整阅读。' } },
        false
      ),
      true
    );
    assert.equal(
      hasExpandableAiDetails(
        { extractedAction: { detail: '第一行\n第二行' } },
        false
      ),
      true
    );
    assert.equal(hasExpandableAiDetails({ summarizedAt: 1700000000000 }, false), true);
    assert.equal(hasExpandableAiDetails({ summaryModel: 'deepseek-chat' }, false), true);
  });

  it('元数据文案按模型与时间是否存在降级', () => {
    assert.equal(
      aiSummaryMetaText({ summaryModel: 'deepseek-chat', timeLabel: '2026/1/2 10:00' }),
      '由 deepseek-chat 于 2026/1/2 10:00 生成'
    );
    assert.equal(aiSummaryMetaText({ timeLabel: '2026/1/2 10:00' }), '2026/1/2 10:00 生成');
    assert.equal(aiSummaryMetaText({ summaryModel: 'deepseek-chat' }), '由 deepseek-chat 生成');
    assert.equal(aiSummaryMetaText({}), '');
  });
});

describe('附件区折叠阈值', () => {
  it('4 个及以内保持全量展示，不出现展开按钮', () => {
    assert.equal(visibleAttachmentCount(0, false), 0);
    assert.equal(visibleAttachmentCount(ATTACHMENT_FOLD_LIMIT, false), ATTACHMENT_FOLD_LIMIT);
    assert.equal(attachmentToggleLabel(ATTACHMENT_FOLD_LIMIT, false), null);
  });

  it('超过 4 个默认只显示前 4 个，展开后显示全部并切换为收起文案', () => {
    assert.equal(visibleAttachmentCount(8, false), 4);
    assert.equal(visibleAttachmentCount(8, true), 8);
    assert.equal(attachmentToggleLabel(8, false), '显示全部 (8)');
    assert.equal(attachmentToggleLabel(8, true), '收起部分附件');
  });
});

describe('跟进雷达限 3 条', () => {
  const items = [1, 2, 3, 4, 5].map((n) => ({ message: { id: `m${n}` } }));

  it('3 条及以内全量展示，超过时默认只显示 3 条', () => {
    assert.equal(visibleFollowUpCount(3, false), 3);
    assert.equal(visibleFollowUpCount(5, false), 3);
    assert.equal(visibleFollowUpCount(5, true), 5);
    assert.equal(followUpToggleLabel(3, false), null);
    assert.equal(followUpToggleLabel(5, false), '查看全部 (5)');
    assert.equal(followUpToggleLabel(5, true), '收起');
  });

  it('选中第 4 条及以后时自动展开，前 3 条不触发自动展开', () => {
    assert.equal(shouldAutoExpandFollowUps('m1', items), false);
    assert.equal(shouldAutoExpandFollowUps('m3', items), false);
    assert.equal(shouldAutoExpandFollowUps('m4', items), true);
    assert.equal(shouldAutoExpandFollowUps(null, items), false);
    assert.equal(shouldAutoExpandFollowUps('missing', items), false);
  });
});

describe('今日聚焦待分类操作条状态机', () => {
  it('按进行中 → 不可用 → 待分类 → 隐藏的优先级切换', () => {
    assert.equal(
      todayTriageBarState({ triaging: true, aiUnavailable: true, hasData: true, unanalyzedCount: 5 }),
      'progress'
    );
    assert.equal(
      todayTriageBarState({ triaging: false, aiUnavailable: true, hasData: true, unanalyzedCount: 5 }),
      'unavailable'
    );
    assert.equal(
      todayTriageBarState({ triaging: false, hasData: true, unanalyzedCount: 5 }),
      'pending'
    );
    assert.equal(
      todayTriageBarState({ triaging: false, hasData: true, unanalyzedCount: 0 }),
      'hidden'
    );
    assert.equal(
      todayTriageBarState({ triaging: false, hasData: false, unanalyzedCount: 5 }),
      'hidden'
    );
  });
});

describe('侧栏文件夹分组与账号徽标收敛', () => {
  const tree = [
    {
      folder: { id: 'inbox', folderType: 'inbox' },
      children: [
        {
          folder: { id: 'custom-child', folderType: 'custom' },
          children: [],
        },
      ],
    },
    { folder: { id: 'sent', folderType: 'sent' }, children: [] },
    { folder: { id: 'junk', folderType: 'junk' }, children: [] },
    {
      folder: { id: 'proj', folderType: 'custom' },
      children: [{ folder: { id: 'proj-sub', folderType: 'custom' }, children: [] }],
    },
    { folder: { id: 'misc', folderType: 'custom' }, children: [] },
  ];

  it('常用系统文件夹直接展示，顶层自定义文件夹进入更多文件夹', () => {
    assert.equal(isCommonSystemFolder('inbox'), true);
    assert.equal(isCommonSystemFolder('junk'), true);
    assert.equal(isCommonSystemFolder('custom'), false);
    const { system, custom } = splitFolderRoots(tree);
    assert.deepEqual(
      system.map((n) => n.folder.id),
      ['inbox', 'sent', 'junk']
    );
    assert.deepEqual(
      custom.map((n) => n.folder.id),
      ['proj', 'misc']
    );
  });

  it('选中自定义文件夹或其子孙节点时触发自动展开', () => {
    const { custom } = splitFolderRoots(tree);
    assert.equal(folderTreeContainsId(custom, 'proj'), true);
    assert.equal(folderTreeContainsId(custom, 'proj-sub'), true);
    assert.equal(folderTreeContainsId(custom, 'inbox'), false);
    assert.equal(folderTreeContainsId(custom, null), false);
  });

  it('账号行只在暂停、同步异常或切到免 VPN 通道时显示徽标', () => {
    assert.equal(
      accountStatusBadge({ paused: false, syncStatus: 'idle', easFallbackEndpoint: 'mail.example.com', activeTransport: 'ews' }),
      null
    );
    assert.deepEqual(accountStatusBadge({ paused: true, syncStatus: 'error' }), {
      label: '已暂停',
      tone: 'paused',
    });
    assert.deepEqual(accountStatusBadge({ paused: false, syncStatus: 'error' }), {
      label: '同步异常',
      tone: 'error',
    });
    assert.deepEqual(
      accountStatusBadge({
        paused: false,
        syncStatus: 'idle',
        easFallbackEndpoint: 'mail.example.com',
        activeTransport: 'eas',
      }),
      { label: '免VPN', tone: 'eas' }
    );
  });
});

describe('侧栏未读数汇总与收件箱聚合角标（#80）', () => {
  const accounts = [
    { id: 'acc-1', paused: false },
    { id: 'acc-2', paused: false },
    { id: 'acc-paused', paused: true },
  ];
  const folders = [
    { id: 'f-1-inbox', accountId: 'acc-1', folderType: 'inbox', unreadCount: 2 },
    { id: 'f-1-sub-a', accountId: 'acc-1', folderType: 'custom', unreadCount: 1 },
    { id: 'f-1-sub-b', accountId: 'acc-1', folderType: 'custom', unreadCount: 2 },
    { id: 'f-1-sent', accountId: 'acc-1', folderType: 'sent', unreadCount: 4 },
    { id: 'f-2-inbox', accountId: 'acc-2', folderType: 'inbox', unreadCount: 5 },
    { id: 'f-2-sub', accountId: 'acc-2', folderType: 'custom', unreadCount: 7 },
    { id: 'f-p-inbox', accountId: 'acc-paused', folderType: 'inbox', unreadCount: 9 },
  ];

  it('全部账号聚合仅汇总未暂停账号的主收件箱未读数，排除子文件夹与其他目录', () => {
    assert.equal(computeInboxUnreadBadge(accounts, folders, 'all'), 7);
  });

  it('选中单账号仅显示该账号主收件箱未读数；暂停或不存在的账号返回 0', () => {
    assert.equal(computeInboxUnreadBadge(accounts, folders, 'acc-1'), 2);
    assert.equal(computeInboxUnreadBadge(accounts, folders, 'acc-2'), 5);
    assert.equal(computeInboxUnreadBadge(accounts, folders, 'acc-paused'), 0);
    assert.equal(computeInboxUnreadBadge(accounts, folders, 'acc-missing'), 0);
  });

  it('收件箱未读数为 0 或负值时不汇总为负数', () => {
    assert.equal(
      computeInboxUnreadBadge(
        [{ id: 'acc-zero', paused: false }],
        [
          { id: 'z-inbox', accountId: 'acc-zero', folderType: 'inbox', unreadCount: 0 },
          { id: 'z-child', accountId: 'acc-zero', folderType: 'custom', unreadCount: 3 },
        ],
        'acc-zero'
      ),
      0
    );
    assert.equal(
      computeInboxUnreadBadge(
        [{ id: 'acc-neg', paused: false }],
        [{ id: 'n-inbox', accountId: 'acc-neg', folderType: 'inbox', unreadCount: -2 }],
        'all'
      ),
      0
    );
  });

  it('文件夹行仅展示自身未读数，0 不显示，不向父级累加', () => {
    assert.equal(folderOwnUnreadBadge({ unreadCount: 0 }), undefined);
    assert.equal(folderOwnUnreadBadge({ unreadCount: -1 }), undefined);
    assert.equal(folderOwnUnreadBadge({ unreadCount: 1 }), 1);
    assert.equal(folderOwnUnreadBadge({ unreadCount: 2 }), 2);
    // 父文件夹自身未读为 0，即使子文件夹分别为 1 和 2，也不显示汇总 3
    assert.equal(
      computeInboxUnreadBadge(
        [{ id: 'acc-parent', paused: false }],
        [
          { id: 'p-inbox', accountId: 'acc-parent', folderType: 'inbox', unreadCount: 0 },
          { id: 'p-child-a', accountId: 'acc-parent', folderType: 'custom', unreadCount: 1 },
          { id: 'p-child-b', accountId: 'acc-parent', folderType: 'custom', unreadCount: 2 },
        ],
        'acc-parent'
      ),
      0
    );
  });

  it('混合负值、孤立账号与多主收件箱按每条非负口径汇总，与后端一致', () => {
    assert.equal(
      computeInboxUnreadBadge(
        [
          { id: 'a1', paused: false },
          { id: 'a2', paused: false },
        ],
        [
          { id: 'f1', accountId: 'a1', folderType: 'inbox', unreadCount: -3 },
          { id: 'f2', accountId: 'a2', folderType: 'inbox', unreadCount: 2 },
          { id: 'f3', accountId: 'a2', folderType: 'inbox', unreadCount: 1 },
          { id: 'f-orphan', accountId: 'deleted-acc', folderType: 'inbox', unreadCount: 8 },
        ],
        'all'
      ),
      3
    );
  });

  it('未读列表刷新自动改选（advance）与恢复选中（restore）严禁自动标读，防止 A→B→C 级联标读', () => {
    assert.equal(shouldMarkReadOnOpen('advance', 'unread', false), false);
    assert.equal(shouldMarkReadOnOpen('advance', 'inbox', false), false);
    assert.equal(shouldMarkReadOnOpen('advance', 'inbox', true), false);
    assert.equal(shouldMarkReadOnOpen('restore', 'unread', false), false);
    assert.equal(shouldMarkReadOnOpen('user-open', 'unread', false), true);
    assert.equal(shouldMarkReadOnOpen('notification', 'inbox', false), true);
    assert.equal(shouldMarkReadOnOpen('user-open', 'drafts', false), false);
    assert.equal(shouldMarkReadOnOpen('user-open', 'drafts', true), true);
  });

  it('迟到的列表与部分失败批次只合并已提交的最新单封意图', () => {
    const commits = createReadCommitTracker();
    const started = commits.snapshot();
    commits.accept({messageId:'a', version:1, isRead:true});
    commits.accept({messageId:'b', version:2, isRead:false});
    assert.equal(commits.accept({messageId:'b', version:1, isRead:true}), false);
    assert.equal(commits.merge({id:'a', isRead:false}, started).isRead, true);
    assert.equal(commits.merge({id:'b', isRead:true}, started).isRead, false);
    assert.equal(commits.merge({id:'c', isRead:false}, started).isRead, false);
    // 即使请求早于提交事件发起，SQLite 中更新的远端同步状态仍优先。
    assert.equal(commits.merge({ id: 'a', isRead: false, readStateRevision: 3 }, started).isRead, false);
    assert.equal(commits.merge({ id: 'a', isRead: false, readStateRevision: 0 }, started).isRead, true);
    assert.equal(commits.merge({id:'b', isRead:true}, commits.snapshot()).isRead, true);
  });

  it('侧栏按当前 SQLite 快照显示，读态事件不叠加或反推增量', () => {
    const commits = createReadCommitTracker();
    const snapshot = (unreadCount: number) => computeInboxUnreadBadge(accounts, [{...folders[0], unreadCount}], 'all');
    assert.equal(snapshot(2), 2);
    commits.accept({messageId:'a', version:1, isRead:true});
    assert.equal(snapshot(1), 1);
    commits.accept({messageId:'a', version:2, isRead:false});
    assert.equal(snapshot(1), 1);
    assert.equal(snapshot(2), 2);
  });
});
