import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import {
  ATTACHMENT_FOLD_LIMIT,
  accountStatusBadge,
  aiSummaryMetaText,
  attachmentToggleLabel,
  folderTreeContainsId,
  followUpToggleLabel,
  hasExpandableAiDetails,
  isCommonSystemFolder,
  shouldAutoExpandFollowUps,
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
