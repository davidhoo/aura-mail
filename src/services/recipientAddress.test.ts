import assert from 'node:assert/strict';
import { test } from 'node:test';
import { recipientAddress, recipientHint } from './recipientAddress.ts';

test('正文可用但地址补拉失败时，不能提示服务器未提供邮箱', () => {
  assert.equal(recipientHint(true, null, null), '正在获取邮箱地址');
  assert.equal(recipientHint(false, '离线', null), '暂时无法获取邮箱地址');
  assert.equal(recipientHint(false, null, { recipientWarning: '超时' }), '暂时无法获取邮箱地址');
  assert.equal(recipientHint(false, null, {}), '未提供邮箱地址');
});

test('复制和撰写只使用可投递地址，排除旧缓存中的 EX 路由', () => {
  assert.equal(recipientAddress('  one@example.test  '), 'one@example.test');
  assert.equal(recipientAddress('EX:/o=Test/cn=Entry'), '');
  assert.equal(recipientAddress('/O=Test/cn=one@example.test'), '');
  assert.equal(recipientAddress(''), '');
});
