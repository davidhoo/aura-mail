import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { contactSearchLabel, contactSearchRequest } from './contactSearch.ts';

describe('contactSearchLabel', () => {
  it('shows the display name and searches by email', () => {
    const label = contactSearchLabel('张三', 'zhangsan@example.com');
    assert.ok(label);
    assert.equal(label.name, '张三');
    assert.equal(label.query, 'zhangsan@example.com');
    assert.equal(label.prefix, '搜索“');
    assert.equal(label.suffix, '”');
    assert.equal(`${label.prefix}${label.name}${label.suffix}`, '搜索“张三”');
    assert.match(label.title, /张三/);
    assert.match(label.title, /zhangsan@example.com/);
    assert.match(label.title, /抄送/);
  });

  it('uses the email when there is no display name', () => {
    const label = contactSearchLabel('  ', 'li@example.com');
    assert.ok(label);
    assert.equal(label.name, 'li@example.com');
    assert.equal(label.query, 'li@example.com');
    assert.equal(`${label.prefix}${label.name}${label.suffix}`, '搜索“li@example.com”');
  });

  it('does not treat the email itself as a display name', () => {
    const label = contactSearchLabel('Person@Example.com', 'person@example.com');
    assert.ok(label);
    assert.equal(label.name, 'person@example.com');
    assert.equal(label.query, 'person@example.com');
  });

  it('hides the action when the card has no email', () => {
    assert.equal(contactSearchLabel('张三', ''), null);
    assert.equal(contactSearchLabel('张三', '   '), null);
  });

  it('keeps the closing quote outside the name so a long name can truncate', () => {
    const name = '这是一个非常非常非常长的显示名称用来验证右引号';
    const label = contactSearchLabel(name, 'person@example.com');
    assert.ok(label);
    assert.equal(label.name, name);
    assert.equal(label.suffix, '”');
    assert.ok(label.title.includes(name));
    assert.ok(!label.name.endsWith('”'));
  });
});

describe('contactSearchRequest', () => {
  it('starts a search without claiming the query is already active', () => {
    assert.deepEqual(contactSearchRequest('a@example.com', ''), {
      query: 'a@example.com',
      rerun: false,
    });
    assert.deepEqual(contactSearchRequest('  b@example.com  ', 'a@example.com'), {
      query: 'b@example.com',
      rerun: false,
    });
  });

  it('asks to search again when the same contact is clicked twice', () => {
    assert.deepEqual(contactSearchRequest('a@example.com', 'a@example.com'), {
      query: 'a@example.com',
      rerun: true,
    });
    assert.deepEqual(contactSearchRequest('  a@example.com ', 'a@example.com'), {
      query: 'a@example.com',
      rerun: true,
    });
  });

  it('does nothing when there is no email', () => {
    assert.equal(contactSearchRequest('', 'a@example.com'), null);
    assert.equal(contactSearchRequest('   ', ''), null);
  });
});
