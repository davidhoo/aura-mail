import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import {
  decideSelection,
  draftScrollIdentity,
  draftsForAccount,
  localDraftIdFromSelection,
  localDraftSelectionId,
  notificationMessageScope,
  moveRemovesFromView,
  nextRowAfterDeparture,
  openedMessageMemoryTarget,
  rememberedDraftAfterLocalCopy,
  sameAccountScope,
  screenRowIds,
  serverDraftOpenStillCurrent,
  searchBodyState,
  searchOwnsNavigation,
  searchResultsReady,
} from './listSelection.ts';

describe('search navigation', () => {
  it('does not fall through to the hidden folder list while results are pending', () => {
    assert.equal(searchOwnsNavigation('项目'), true);
    assert.equal(searchResultsReady('项目', null, false), false);
    assert.equal(searchResultsReady('项目', '旧词', true), false);
  });

  it('allows navigation only inside the current query results', () => {
    assert.equal(searchResultsReady('项目', '项目', true), true);
    assert.equal(searchOwnsNavigation('  '), false);
  });

  it('shows a failure instead of an endless searching state', () => {
    assert.equal(
      searchBodyState({
        query: '项目',
        hasResult: false,
        searching: false,
        error: '网络中断',
      }),
      'error'
    );
    assert.equal(
      searchBodyState({
        query: '项目',
        hasResult: false,
        searching: true,
        error: null,
      }),
      'pending'
    );
    assert.equal(
      searchBodyState({
        query: '',
        hasResult: false,
        searching: true,
        error: '网络中断',
      }),
      'idle'
    );
  });
});

describe('notificationMessageScope', () => {
  it('opens a regular inbox mail in its account inbox view', () => {
    assert.deepEqual(
      notificationMessageScope({
        accountId: 'acc-1',
        folderId: 'fld-inbox',
        folderType: 'inbox',
      }),
      { accountId: 'acc-1', view: 'inbox', folderId: null }
    );
  });

  it('opens a mail in a custom folder through the folder view', () => {
    assert.deepEqual(
      notificationMessageScope({
        accountId: 'acc-1',
        folderId: 'fld-custom',
        folderType: 'custom',
      }),
      { accountId: 'acc-1', view: 'folder', folderId: 'fld-custom' }
    );
  });

  it('switches to archived or snoozed views for filtered mails', () => {
    assert.deepEqual(
      notificationMessageScope({
        accountId: 'acc-1',
        folderId: 'fld-inbox',
        folderType: 'inbox',
        localArchived: true,
        localSnoozedUntil: '明天上午 09:00',
      }),
      { accountId: 'acc-1', view: 'archived', folderId: null }
    );
    assert.deepEqual(
      notificationMessageScope({
        accountId: 'acc-1',
        folderId: 'fld-inbox',
        folderType: 'inbox',
        localSnoozedUntil: '明天上午 09:00',
      }),
      { accountId: 'acc-1', view: 'snoozed', folderId: null }
    );
  });

  it('falls back to the folder view when folder metadata is missing', () => {
    assert.deepEqual(
      notificationMessageScope({
        accountId: '',
        folderId: 'fld-unknown',
        folderType: '',
      }),
      { accountId: 'all', view: 'folder', folderId: 'fld-unknown' }
    );
  });
});

describe('decideSelection', () => {
  it('keeps the remembered mail when the list request has not succeeded', () => {
    const decision = decideSelection({
      ready: false,
      searchActive: false,
      scopeChanged: true,
      selectedId: null,
      rememberedId: 'm3',
      visibleIds: new Set<string>(),
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'keep');
    assert.equal(decision.dropRemembered, false);
    assert.equal(decision.markApplied, false);
  });

  it('does not load a hidden folder mail while search results are still pending', () => {
    const decision = decideSelection({
      ready: false,
      searchActive: true,
      scopeChanged: true,
      selectedId: null,
      rememberedId: 'inbox-first',
      visibleIds: new Set<string>(),
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'keep');
    assert.equal(decision.loadId, null);
    assert.equal(decision.dropRemembered, false);
  });

  it('restores a draft row the same way as any other list', () => {
    const draftId = localDraftSelectionId('d1');
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: true,
      selectedId: null,
      rememberedId: draftId,
      visibleIds: new Set([draftId, 'server-1']),
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'load');
    assert.equal(decision.loadId, draftId);
  });

  it('drops a remembered mail only after a successful load proves it is gone', () => {
    const missing = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: true,
      selectedId: 'm3',
      rememberedId: 'm3',
      visibleIds: new Set(['m1']),
      searchPinnedId: null,
    });
    assert.equal(missing.dropRemembered, true);
    assert.equal(missing.action, 'clear');
  });
});

describe('draftsForAccount', () => {
  it('keeps each account separate and hides the server copy of a local draft', () => {
    const rows = draftsForAccount(
      'acc-a',
      [
        { id: 'local-a', accountId: 'acc-a', remoteId: 'remote-1' },
        { id: 'local-b', accountId: 'acc-b', remoteId: '' },
      ],
      [
        { id: 'server-1', accountId: 'acc-a', remoteId: 'remote-1' },
        { id: 'server-2', accountId: 'acc-a', remoteId: 'remote-2' },
        { id: 'server-b', accountId: 'acc-b', remoteId: 'remote-b' },
      ]
    );
    assert.deepEqual(rows.local.map((row) => row.id), ['local-a']);
    assert.deepEqual(rows.server.map((row) => row.id), ['server-2']);
    assert.equal(localDraftIdFromSelection(localDraftSelectionId('local-a')), 'local-a');
  });

  it('keeps the selection on the local copy after the server row is hidden', () => {
    const visible = new Set([localDraftSelectionId('local-a'), 'server-2']);
    assert.equal(
      rememberedDraftAfterLocalCopy('server-1', [{ id: 'local-a', remoteId: 'remote-1' }], [{ id: 'server-1', remoteId: 'remote-1' }], visible),
      localDraftSelectionId('local-a')
    );
    assert.equal(
      rememberedDraftAfterLocalCopy('server-2', [{ id: 'local-a', remoteId: 'remote-1' }], [{ id: 'server-2', remoteId: 'remote-2' }], visible),
      'server-2'
    );
    assert.equal(
      rememberedDraftAfterLocalCopy('server-1', [{ id: 'local-a', remoteId: 'remote-1' }], [{ id: 'server-1', remoteId: 'remote-1' }], new Set(['server-2'])),
      'server-1'
    );
  });

  it('ignores drafts that belong to another account when deciding whether to scroll', () => {
    const local = [
      { id: 'local-a', accountId: 'acc-a', remoteId: '' },
      { id: 'local-b', accountId: 'acc-b', remoteId: '' },
    ];
    const server = [{ id: 'server-2', accountId: 'acc-a', remoteId: 'remote-2' }];
    const before = draftScrollIdentity('acc-a', local, server);
    const afterOtherAccount = draftScrollIdentity(
      'acc-a',
      [...local, { id: 'local-c', accountId: 'acc-b', remoteId: '' }],
      server
    );
    const afterThisAccount = draftScrollIdentity(
      'acc-a',
      local,
      [...server, { id: 'server-3', accountId: 'acc-a', remoteId: 'remote-3' }]
    );
    assert.equal(afterOtherAccount, before);
    assert.notEqual(afterThisAccount, before);
  });
});

describe('search scope', () => {
  it('keeps a finished search when returning to inbox in the same account', () => {
    assert.equal(sameAccountScope('acc\u001ffolder\u001ff1', 'acc\u001finbox\u001f'), true);
    assert.equal(sameAccountScope('all\u001ffolder\u001ff1', 'acc\u001finbox\u001f'), false);
  });
});

describe('server draft open', () => {
  const base = {
    requestScopeKey: 'acc-a\u001fdrafts\u001f',
    currentScopeKey: 'acc-a\u001fdrafts\u001f',
    searchActive: false,
    selectedId: 'server-1',
    serverMessageId: 'server-1',
    localDraftId: 'local-a',
    requestEpoch: 1,
    currentEpoch: 1,
  };

  it('applies only while the same list still has that draft selected', () => {
    assert.equal(serverDraftOpenStillCurrent(base), true);
    assert.equal(
      serverDraftOpenStillCurrent({ ...base, selectedId: localDraftSelectionId('local-a') }),
      true
    );
  });

  it('drops a late result after the user switches lists or selects another draft', () => {
    assert.equal(
      serverDraftOpenStillCurrent({ ...base, currentScopeKey: 'acc-b\u001fdrafts\u001f' }),
      false
    );
    assert.equal(
      serverDraftOpenStillCurrent({ ...base, selectedId: localDraftSelectionId('other') }),
      false
    );
    assert.equal(serverDraftOpenStillCurrent({ ...base, searchActive: true }), false);
    assert.equal(serverDraftOpenStillCurrent({ ...base, currentEpoch: 2 }), false);
  });
});

describe('openedMessageMemoryTarget', () => {
  it('remembers a draft that is open in the current list', () => {
    assert.equal(
      openedMessageMemoryTarget({
        remember: true,
        searchActive: false,
        inCurrentResults: true,
      }),
      'list'
    );
  });

  it('does not write the underlying list while search is active', () => {
    assert.equal(
      openedMessageMemoryTarget({
        remember: true,
        searchActive: true,
        inCurrentResults: false,
      }),
      'none'
    );
    assert.equal(
      openedMessageMemoryTarget({
        remember: true,
        searchActive: true,
        inCurrentResults: true,
      }),
      'search'
    );
  });
});

describe('screen rows', () => {
  it('orders today by the rows on screen and skips group headers', () => {
    assert.deepEqual(
      screenRowIds({
        searchActive: false,
        view: 'today',
        todayActionIds: ['a1', 'a2'],
        todayWaitingIds: ['w1'],
        todayNoiseMessageIds: [
          ['n1', 'n2'],
          ['n3'],
        ],
        messageIds: ['inbox-row'],
      }),
      ['a1', 'a2', 'w1', 'n1', 'n2', 'n3']
    );
  });

  it('uses this search result while search is active', () => {
    assert.deepEqual(
      screenRowIds({
        searchActive: true,
        view: 'inbox',
        searchIds: ['s1', 's2'],
        messageIds: ['m1'],
      }),
      ['s1', 's2']
    );
  });
});

describe('moveRemovesFromView', () => {
  it('keeps mail that is still in the current view', () => {
    assert.equal(
      moveRemovesFromView({
        view: 'inbox',
        folderId: null,
        targetFolderId: 'inbox-1',
        targetFolderType: 'inbox',
      }),
      false
    );
    assert.equal(
      moveRemovesFromView({
        view: 'starred',
        folderId: null,
        targetFolderId: 'custom-1',
        targetFolderType: 'custom',
      }),
      false
    );
    assert.equal(
      moveRemovesFromView({
        view: 'archived',
        folderId: null,
        targetFolderId: 'custom-1',
        targetFolderType: 'custom',
      }),
      false
    );
    assert.equal(
      moveRemovesFromView({
        view: 'folder',
        folderId: 'custom-1',
        targetFolderId: 'custom-1',
        targetFolderType: 'custom',
      }),
      false
    );
  });

  it('leaves the inbox or folder list when the mail moves out', () => {
    assert.equal(
      moveRemovesFromView({
        view: 'inbox',
        folderId: null,
        targetFolderId: 'custom-1',
        targetFolderType: 'custom',
      }),
      true
    );
    assert.equal(
      moveRemovesFromView({
        view: 'folder',
        folderId: 'inbox-1',
        targetFolderId: 'custom-1',
        targetFolderType: 'custom',
      }),
      true
    );
  });

  it('waits for today to reload instead of guessing from the folder', () => {
    assert.equal(
      moveRemovesFromView({
        view: 'today',
        folderId: null,
        targetFolderId: 'custom-1',
        targetFolderType: 'custom',
      }),
      false
    );
  });
});

describe('same-list departure', () => {
  const order = ['m1', 'm2', 'm3', 'm4', 'm5'];

  it('selects the row below the open mail', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: 'm3',
      rememberedId: 'm3',
      visibleIds: new Set(['m1', 'm2', 'm4', 'm5']),
      previousOrderedIds: order,
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'load');
    assert.equal(decision.loadId, 'm4');
    assert.equal(decision.advance, true);
    assert.equal(decision.dropRemembered, false);
  });

  it('selects the row above when the open mail was last', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: 'm5',
      rememberedId: 'm5',
      visibleIds: new Set(['m1', 'm2', 'm3', 'm4']),
      previousOrderedIds: order,
      searchPinnedId: null,
    });
    assert.equal(decision.loadId, 'm4');
    assert.equal(decision.advance, true);
  });

  it('clears the detail when that mail was the only row', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: 'only',
      rememberedId: 'only',
      visibleIds: new Set<string>(),
      previousOrderedIds: ['only'],
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'clear');
    assert.equal(decision.loadId, null);
    assert.equal(decision.advance, false);
    assert.equal(decision.dropRemembered, true);
  });

  it('skips a removed run and still looks down before up', () => {
    const down = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: 'm2',
      rememberedId: 'm2',
      visibleIds: new Set(['m1', 'm5']),
      previousOrderedIds: order,
      searchPinnedId: null,
    });
    assert.equal(down.loadId, 'm5');
    assert.equal(
      nextRowAfterDeparture(order, 'm2', new Set(['m2', 'm3', 'm4'])),
      'm5'
    );

    const up = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: 'm4',
      rememberedId: 'm4',
      visibleIds: new Set(['m1', 'm2']),
      previousOrderedIds: order,
      searchPinnedId: null,
    });
    assert.equal(up.loadId, 'm2');
    assert.equal(nextRowAfterDeparture(['a', 'b', 'c', 'd'], 'c', new Set(['a', 'c'])), 'd');
  });

  it('keeps the open mail when only other rows leave', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: 'm3',
      rememberedId: 'm3',
      visibleIds: new Set(['m2', 'm3', 'm5']),
      previousOrderedIds: order,
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'keep');
    assert.equal(decision.advance, false);
    assert.equal(decision.dropRemembered, false);
    assert.equal(decision.loadId, null);
  });

  it('advances inside the current search without dropping the pre-search list', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: true,
      scopeChanged: false,
      selectedId: 's2',
      rememberedId: 'inbox-before',
      visibleIds: new Set(['s1', 's3']),
      previousOrderedIds: ['s1', 's2', 's3'],
      searchPinnedId: 's2',
    });
    assert.equal(decision.action, 'load');
    assert.equal(decision.loadId, 's3');
    assert.equal(decision.nextSearchPin, 's3');
    assert.equal(decision.dropRemembered, false);
    assert.equal(decision.advance, true);
    assert.equal(
      openedMessageMemoryTarget({
        remember: true,
        searchActive: true,
        inCurrentResults: true,
      }),
      'search'
    );
  });

  it('does not pick a neighbor when the search list itself changed', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: true,
      scopeChanged: true,
      selectedId: 's2',
      rememberedId: 'inbox-before',
      visibleIds: new Set(['s1', 's3']),
      previousOrderedIds: ['s1', 's2', 's3'],
      searchPinnedId: 's2',
    });
    assert.equal(decision.action, 'clear');
    assert.equal(decision.loadId, null);
    assert.equal(decision.nextSearchPin, null);
    assert.equal(decision.dropRemembered, false);
    assert.equal(decision.advance, false);
  });

  it('stays blank when a different list has lost its remembered mail', () => {
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: true,
      selectedId: 'gone',
      rememberedId: 'gone',
      visibleIds: new Set(['m1', 'm2']),
      previousOrderedIds: ['m1', 'gone', 'm2'],
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'clear');
    assert.equal(decision.loadId, null);
    assert.equal(decision.dropRemembered, true);
    assert.equal(decision.advance, false);
  });

  it('keeps a server draft that was replaced by its visible local copy', () => {
    const localId = localDraftSelectionId('local-a');
    const decision = decideSelection({
      ready: true,
      searchActive: false,
      scopeChanged: false,
      selectedId: localId,
      rememberedId: localId,
      visibleIds: new Set([localId, 'server-2']),
      previousOrderedIds: ['server-1', 'server-2'],
      searchPinnedId: null,
    });
    assert.equal(decision.action, 'keep');
    assert.equal(decision.advance, false);
    assert.equal(decision.dropRemembered, false);
  });
});
