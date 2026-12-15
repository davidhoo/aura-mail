// 交互增强：协议/AI 方案 Tabs、代码块一键复制、站内搜索过滤、点击放大灯箱、滚动目录高亮
document.addEventListener('DOMContentLoaded', () => {
  // 1. 通用 Tabs 切换
  document.querySelectorAll('[data-tabs]').forEach((group) => {
    const buttons = group.querySelectorAll('.tab-btn');
    const panels = group.querySelectorAll('.tab-panel');
    buttons.forEach((btn) => {
      btn.addEventListener('click', () => {
        const target = btn.getAttribute('data-target');
        buttons.forEach((b) => b.classList.toggle('active', b === btn));
        panels.forEach((p) => p.classList.toggle('active', p.id === target));
      });
    });
  });

  // 2. 代码块一键复制
  document.querySelectorAll('.copy-btn').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const code = btn.parentElement?.querySelector('pre')?.textContent || '';
      try {
        await navigator.clipboard.writeText(code.trim());
        const old = btn.textContent;
        btn.textContent = '已复制';
        setTimeout(() => {
          btn.textContent = old;
        }, 1600);
      } catch {
        btn.textContent = '请手动复制';
      }
    });
  });

  // 3. 图片点击放大灯箱
  const lightbox = document.getElementById('lightbox');
  const lightboxImg = document.getElementById('lightbox-img');
  if (lightbox && lightboxImg) {
    document.querySelectorAll('[data-zoom]').forEach((img) => {
      img.addEventListener('click', () => {
        lightboxImg.setAttribute('src', img.getAttribute('src') || '');
        lightboxImg.setAttribute('alt', img.getAttribute('alt') || '');
        lightbox.classList.add('open');
      });
    });
    lightbox.addEventListener('click', () => lightbox.classList.remove('open'));
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') lightbox.classList.remove('open');
    });
  }

  // 4. 站内搜索过滤（即时过滤章节与 FAQ）
  const searchInput = document.getElementById('doc-search');
  const sections = Array.from(document.querySelectorAll('[data-searchable]'));
  const emptyNotice = document.getElementById('search-empty');
  if (searchInput) {
    searchInput.addEventListener('input', () => {
      const q = searchInput.value.trim().toLowerCase();
      let visibleCount = 0;
      sections.forEach((sec) => {
        if (!q) {
          sec.style.display = '';
          visibleCount += 1;
          return;
        }
        const matched = (sec.textContent || '').toLowerCase().includes(q);
        sec.style.display = matched ? '' : 'none';
        if (matched) visibleCount += 1;
      });
      if (emptyNotice) {
        emptyNotice.style.display = q && visibleCount === 0 ? 'block' : 'none';
      }
    });
  }

  // 5. 滚动同步左侧目录高亮
  const navLinks = Array.from(document.querySelectorAll('.sidebar .nav-link'));
  const targets = navLinks
    .map((a) => document.querySelector(a.getAttribute('href') || ''))
    .filter(Boolean);

  if ('IntersectionObserver' in window && targets.length > 0) {
    const observer = new IntersectionObserver(
      (entries) => {
        entries.forEach((entry) => {
          if (entry.isIntersecting) {
            const id = `#${entry.target.id}`;
            navLinks.forEach((l) => l.classList.toggle('active', l.getAttribute('href') === id));
          }
        });
      },
      { rootMargin: '-18% 0px -70% 0px' }
    );
    targets.forEach((t) => observer.observe(t));
  }
});
