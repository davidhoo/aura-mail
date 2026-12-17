/**
 * 联系人卡片上的「搜索“xxx”」。
 * 按钮展示可读姓名，实际写入搜索框的是邮箱，避免同名撞在一起。
 */

export interface ContactSearchLabel {
  /** 引号之间的名字；没有显示名时就是邮箱。 */
  name: string;
  /** 写入搜索框并真正检索的词。 */
  query: string;
  /** 悬停时的完整说明，使用未截断的姓名和邮箱。 */
  title: string;
  /** 固定前缀，截断时不参与省略。 */
  prefix: '搜索“';
  /** 固定右引号，名字再长也要留在卡片里。 */
  suffix: '”';
}

export function contactSearchLabel(name: string, email: string): ContactSearchLabel | null {
  const query = email.trim();
  if (!query) return null;
  const raw = name.trim();
  const hasName = raw.length > 0 && raw.toLowerCase() !== query.toLowerCase();
  const visible = hasName ? raw : query;
  const title = hasName
    ? `搜索与${visible}（${query}）的全部往来邮件，包括对方发来的、发给对方的和抄送给对方的`
    : `搜索与 ${query} 的全部往来邮件，包括对方发来的、发给对方的和抄送给对方的`;
  return { name: visible, query, title, prefix: '搜索“', suffix: '”' };
}

/**
 * 从联系人卡片发起搜索。
 * 同一个邮箱再点一次时 rerun 为 true：调用方必须重新检索，不能因为查询词没变就什么都不做。
 */
export function contactSearchRequest(
  email: string,
  committedQuery: string
): { query: string; rerun: boolean } | null {
  const query = email.trim();
  if (!query) return null;
  return { query, rerun: query === committedQuery.trim() };
}
