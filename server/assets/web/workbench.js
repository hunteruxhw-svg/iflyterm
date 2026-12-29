// Desktop Right Workbench (3-Tab Monitor + Safe In-App File/Log Previewer) & Ctrl+K Command Palette (M2).

import { fetchMonitor, headFile, fileDownloadUrl, fetchFileBlob } from './api.js';
import { escapeHtml, renderMarkdown, formatFileSize, shortConvId } from './markdown.js';

const MAX_PREVIEW_BYTES = 1024 * 1024; // 1 MiB strict cap to prevent large-log OOM
const IMAGE_EXT_RE = /\.(png|jpe?g|webp|gif)$/i;
const FORCE_TEXT_XSS_RE = /\.(html?|svg|xhtml)$/i;
const MARKDOWN_EXT_RE = /\.(md|markdown)$/i;
const BINARY_EXT_RE = /\.(apk|aab|ipa|exe|msi|dll|so|dylib|dmg|pkg|deb|rpm|zip|tar|gz|tgz|7z|rar|pdf|docx?|xlsx?|pptx?|mp4|mov|mp3|wav|woff2?|ttf|otf)$/i;

// Safe streaming reader with strict 1 MiB byte cap when Content-Length is missing.
async function fetchTextCapped(filePath, signal) {
  const res = await fetch(fileDownloadUrl(filePath), { credentials: 'same-origin', signal });
  if (!res.ok) throw new Error('HTTP ' + res.status);
  const cl = Number(res.headers.get('Content-Length') || '-1');
  if (Number.isFinite(cl) && cl > MAX_PREVIEW_BYTES) {
    return { tooLarge: true, size: cl, text: '' };
  }
  if (!res.body || !res.body.getReader) {
    const buf = await res.arrayBuffer();
    if (buf.byteLength > MAX_PREVIEW_BYTES) return { tooLarge: true, size: buf.byteLength, text: '' };
    return { tooLarge: false, size: buf.byteLength, text: new TextDecoder('utf-8').decode(buf) };
  }
  const reader = res.body.getReader();
  const chunks = [];
  let total = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > MAX_PREVIEW_BYTES) {
        try { await reader.cancel(); } catch {}
        return { tooLarge: true, size: total, text: '' };
      }
      chunks.push(value);
    }
  } finally {
    try { reader.releaseLock(); } catch {}
  }
  const merged = new Uint8Array(total);
  let off = 0;
  for (const c of chunks) {
    merged.set(c, off);
    off += c.byteLength;
  }
  return { tooLarge: false, size: total, text: new TextDecoder('utf-8').decode(merged) };
}

export class FilePreviewController {
  constructor({ mountEl, onCopy }) {
    this.mountEl = mountEl;
    this.onCopy = onCopy;
    this.currentPath = '';
    this.currentText = '';
    this.mdRenderMode = true;
    this.blobUrl = '';
    this.abortCtrl = null;
  }

  clearBlob() {
    if (this.abortCtrl) { this.abortCtrl.abort(); this.abortCtrl = null; }
    if (this.blobUrl) {
      try { URL.revokeObjectURL(this.blobUrl); } catch {}
      this.blobUrl = '';
    }
  }

  async open(filePath) {
    this.clearBlob();
    this.currentPath = filePath || '';
    this.currentText = '';
    if (!this.currentPath) {
      this.mountEl.innerHTML = '<div class="empty-hint">点击消息中的文件链接、代码文件或后台任务日志即可在此预览</div>';
      return;
    }

    const baseName = this.currentPath.replace(/^.*[/\\]/, '');
    const dlUrl = fileDownloadUrl(this.currentPath);
    const headerBar = (extraInfo = '', extraBtns = '') =>
      '<div class="preview-head">'
      + '<div class="preview-title-wrap"><div class="preview-name" title="' + escapeHtml(this.currentPath) + '">' + escapeHtml(baseName) + '</div>'
      + '<div class="preview-path">' + escapeHtml(extraInfo || this.currentPath) + '</div></div>'
      + '<div class="preview-actions">' + extraBtns
      + '<a class="mini-btn" style="text-decoration:none" href="' + escapeHtml(dlUrl) + '" download>下载原文件</a>'
      + '</div></div>';

    if (BINARY_EXT_RE.test(baseName)) {
      const info = await headFile(this.currentPath).catch(() => null);
      const sz = info && info.size >= 0 ? formatFileSize(info.size) : '未知大小';
      this.mountEl.innerHTML = headerBar('二进制文件 · ' + sz)
        + '<div class="empty-hint" style="padding:36px 16px">该文件为二进制格式（' + escapeHtml(sz) + '），不支持文本预览，请点击右上角「下载原文件」。</div>';
      return;
    }

    this.mountEl.innerHTML = headerBar('正在检查文件...') + '<div class="empty-hint">加载中...</div>';
    const ac = new AbortController();
    this.abortCtrl = ac;

    try {
      if (IMAGE_EXT_RE.test(baseName)) {
        const blob = await fetchFileBlob(this.currentPath, ac.signal);
        if (this.abortCtrl !== ac) return;
        this.blobUrl = URL.createObjectURL(blob);
        this.mountEl.innerHTML = headerBar('图片 · ' + formatFileSize(blob.size))
          + '<div class="preview-img-wrap"><img src="' + this.blobUrl + '" alt="' + escapeHtml(baseName) + '"></div>';
        return;
      }

      // 1. Always HEAD first to reject > 1 MiB files before downloading body
      const meta = await headFile(this.currentPath).catch(() => null);
      if (this.abortCtrl !== ac) return;
      if (meta && meta.size > MAX_PREVIEW_BYTES) {
        this.mountEl.innerHTML = headerBar('大小 ' + formatFileSize(meta.size) + ' · 超出 1 MB 预览上限')
          + '<div class="empty-hint" style="padding:36px 16px">文件体积较大（' + escapeHtml(formatFileSize(meta.size))
          + '），为防止浏览器内存溢出已跳过站内加载，请点击右上角「下载原文件」查看。</div>';
        return;
      }

      // 2. Stream-read with strict 1 MiB byte cap fallback
      const res = await fetchTextCapped(this.currentPath, ac.signal);
      if (this.abortCtrl !== ac) return;
      if (res.tooLarge) {
        this.mountEl.innerHTML = headerBar('超出 1 MB 预览上限')
          + '<div class="empty-hint" style="padding:36px 16px">文件体积超过 1 MB 预览保护上限，请点击右上角「下载原文件」。</div>';
        return;
      }

      this.currentText = res.text;
      const isForceTextXss = FORCE_TEXT_XSS_RE.test(baseName);
      const isMd = MARKDOWN_EXT_RE.test(baseName) && !isForceTextXss;
      this._renderTextContent(baseName, res.size, isForceTextXss, isMd);
    } catch (e) {
      if (e.name === 'AbortError') return;
      this.mountEl.innerHTML = headerBar('加载失败')
        + '<div class="empty-hint" style="color:var(--status-red)">无法预览该文件：' + escapeHtml(e.message) + '</div>';
    }
  }

  _renderTextContent(baseName, size, isForceTextXss, isMd) {
    const dlUrl = fileDownloadUrl(this.currentPath);
    const infoParts = [formatFileSize(size)];
    if (isForceTextXss) infoParts.push('已按纯源码安全预览');
    const extraBtns = (isMd
      ? '<button type="button" class="mini-btn" id="btnPrevToggleMd">' + (this.mdRenderMode ? '看源码' : '看渲染') + '</button>'
      : '')
      + '<button type="button" class="mini-btn" id="btnPrevCopy">复制内容</button>';

    const head = '<div class="preview-head">'
      + '<div class="preview-title-wrap"><div class="preview-name" title="' + escapeHtml(this.currentPath) + '">' + escapeHtml(baseName) + '</div>'
      + '<div class="preview-path">' + escapeHtml(infoParts.join(' · ')) + '</div></div>'
      + '<div class="preview-actions">' + extraBtns
      + '<a class="mini-btn" style="text-decoration:none" href="' + escapeHtml(dlUrl) + '" download>下载</a>'
      + '</div></div>';

    let bodyHtml;
    if (isMd && this.mdRenderMode) {
      bodyHtml = '<div class="preview-md-body md-body">' + renderMarkdown(this.currentText) + '</div>';
    } else {
      // Strictly escaped plain-text code view (never injects HTML/SVG into DOM)
      const lines = this.currentText.split('\n');
      const numbered = lines.map((ln, i) =>
        '<div class="code-ln"><span class="ln-no">' + (i + 1) + '</span><span class="ln-txt">' + escapeHtml(ln) + '</span></div>'
      ).join('');
      bodyHtml = '<div class="preview-code-body">' + numbered + '</div>';
    }

    this.mountEl.innerHTML = head + bodyHtml;
    const copyBtn = this.mountEl.querySelector('#btnPrevCopy');
    if (copyBtn) copyBtn.onclick = () => this.onCopy && this.onCopy(this.currentText, '已复制文件内容');
    const mdBtn = this.mountEl.querySelector('#btnPrevToggleMd');
    if (mdBtn) {
      mdBtn.onclick = () => {
        this.mdRenderMode = !this.mdRenderMode;
        this._renderTextContent(baseName, size, isForceTextXss, isMd);
      };
    }
  }
}

export class MonitorPanelController {
  constructor({ mountEl, onOpenSubSession, onPreviewFile }) {
    this.mountEl = mountEl;
    this.onOpenSubSession = onOpenSubSession;
    this.onPreviewFile = onPreviewFile;
    this.subTab = 'sessions'; // sessions | tasks | context
    this.data = null;
    this.pollTimer = null;
    this.active = false;
    this.refreshGen = 0;
    this.getTarget = null;
  }

  start(getTarget) {
    this.getTarget = getTarget;
    this.active = true;
    // Initial fetch does NOT carry include_rbuild=1 unless user is on tasks tab
    this.refresh(this.subTab === 'tasks');
    if (this.pollTimer) clearInterval(this.pollTimer);
    this.pollTimer = setInterval(() => {
      if (this.active && !document.hidden) {
        // Routine polling never carries include_rbuild=1 to keep backend light
        this.refresh(false);
      }
    }, 5000);
  }

  stop() {
    this.active = false;
    this.refreshGen++;
    if (this.pollTimer) { clearInterval(this.pollTimer); this.pollTimer = null; }
  }

  async refresh(includeRbuild = false) {
    if (!this.getTarget || !this.active) return;
    const t = this.getTarget();
    if (!t || !t.conversationId) {
      this.mountEl.innerHTML = '<div class="empty-hint">请选择已绑定对话的会话查看监控</div>';
      return;
    }
    const gen = ++this.refreshGen;
    try {
      const data = await fetchMonitor({
        conversationId: t.conversationId,
        rootConversationId: t.rootConversationId || t.conversationId,
        pid: t.boundPid,
        includeRbuild
      });
      if (!this.active || gen !== this.refreshGen) return;
      this.data = data;
      this.render();
    } catch (e) {
      if (!this.active || gen !== this.refreshGen) return;
      this.mountEl.innerHTML = '<div class="empty-hint">监控加载失败：' + escapeHtml(e.message) + '</div>';
    }
  }

  render() {
    const d = this.data;
    if (!d) return;
    const sessions = d.sessions || [];
    const tasks = d.tasks || [];
    const ctx = d.context || {};

    let html = '<div class="mon-subtabs">'
      + '<button type="button" class="mon-subtab' + (this.subTab === 'sessions' ? ' active' : '') + '" data-mtab="sessions">会话 (' + sessions.length + ')</button>'
      + '<button type="button" class="mon-subtab' + (this.subTab === 'tasks' ? ' active' : '') + '" data-mtab="tasks">任务 (' + tasks.length + ')</button>'
      + '<button type="button" class="mon-subtab' + (this.subTab === 'context' ? ' active' : '') + '" data-mtab="context">Context</button>'
      + '<button type="button" class="mini-btn" data-mact="refresh" title="刷新（Task 页同时刷新远端构建）" style="margin-left:auto">↻</button>'
      + '</div><div class="mon-body">';

    if (this.subTab === 'sessions') {
      if (!sessions.length) {
        html += '<div class="empty-hint">暂无子 Agent 或 /btw 会话</div>';
      } else {
        html += sessions.map(s =>
          '<button type="button" class="mon-card" data-sub-cid="' + escapeHtml(s.conversation_id)
          + '" data-sub-kind="' + escapeHtml(s.kind) + '" data-sub-title="' + escapeHtml(s.title || s.role || s.kind) + '">'
          + '<div class="mon-card-top"><span>' + (s.kind === 'main' ? '🏠 主会话 · ' : (s.kind === 'btw' ? '💬 /btw · ' : '🤖 '))
          + escapeHtml(s.title || s.role || shortConvId(s.conversation_id)) + '</span>'
          + '<span class="status-badge ' + escapeHtml(s.status || 'done') + '">' + escapeHtml(s.status || 'done') + '</span></div>'
          + (s.preview ? '<div class="mon-card-sub">' + escapeHtml(s.preview) + '</div>' : '')
          + '<div class="mon-card-meta">' + escapeHtml([shortConvId(s.conversation_id), s.model, s.step_count ? (s.step_count + ' 步') : ''].filter(Boolean).join(' · ')) + '</div>'
          + '</button>'
        ).join('');
      }
    } else if (this.subTab === 'tasks') {
      if (!tasks.length) {
        html += '<div class="empty-hint" style="padding:18px">当前无后台任务</div>';
      } else {
        html += tasks.map(t =>
          '<div class="mon-card" style="cursor:default">'
          + '<div class="mon-card-top"><span>' + escapeHtml(t.description || t.task_id) + '</span>'
          + '<span class="status-badge ' + (t.status === 'failed' ? 'error' : (t.status === 'running' ? 'running' : 'idle')) + '">' + escapeHtml(t.status || '') + '</span></div>'
          + '<div class="mon-card-meta">'
          + '<span>' + escapeHtml([t.duration, t.log_bytes ? formatFileSize(t.log_bytes) : ''].filter(Boolean).join(' · ')) + '</span>'
          + (t.log_path ? ' <button type="button" class="mini-btn" data-log-path="' + escapeHtml(t.log_path) + '">查看日志</button>' : '')
          + '</div></div>'
        ).join('');
      }
      const extBuilds = d.external_builds || [];
      if (extBuilds.length > 0) {
        html += '<div class="section-header"><span>远端构建节点</span></div>';
        html += extBuilds.map(b =>
          '<div class="mon-card" style="cursor:default"><div class="mon-card-top"><span>' + escapeHtml(b.name) + '</span>'
          + '<span class="status-badge">' + escapeHtml(b.status) + '</span></div>'
          + (b.output ? '<pre class="tool-pre" style="max-height:110px">' + escapeHtml(b.output) + '</pre>' : '')
          + '</div>'
        ).join('');
      }
    } else {
      const pct = Math.min(100, Math.max(0, Number(ctx.context_percent || 0)));
      const barCol = pct >= 85 ? 'var(--status-red)' : (pct >= 65 ? 'var(--status-amber)' : 'var(--accent-blue)');
      html += '<div class="ctx-box">'
        + '<div style="display:flex;justify-content:space-between;font-size:13px;font-weight:600;margin-bottom:6px">'
        + '<span>上下文使用率</span><span>' + pct.toFixed(1) + '%</span></div>'
        + '<div class="ctx-bar-track"><div class="ctx-bar-fill" style="width:' + pct.toFixed(1) + '%;background:' + barCol + '"></div></div>'
        + '<div style="font-size:12px;color:var(--text-muted);margin-top:6px">'
        + escapeHtml((ctx.context_used || 0).toLocaleString() + ' / ' + (ctx.context_limit || 1000000).toLocaleString() + ' tokens')
        + (ctx.model ? ' · ' + escapeHtml(ctx.model) : '') + '</div></div>'
        + '<div class="ctx-grid">'
        + '<div class="ctx-stat"><div class="ctx-val">' + (ctx.user_turns || 0) + '</div><div class="ctx-lbl">用户轮次</div></div>'
        + '<div class="ctx-stat"><div class="ctx-val">' + (ctx.total_steps || 0) + '</div><div class="ctx-lbl">总步骤</div></div>'
        + '<div class="ctx-stat"><div class="ctx-val">' + (ctx.tool_calls_count || 0) + '</div><div class="ctx-lbl">工具调用</div></div>'
        + '<div class="ctx-stat"><div class="ctx-val">' + Math.round(Number(ctx.cache_hit_percent || 0)) + '%</div><div class="ctx-lbl">缓存命中</div></div>'
        + '<div class="ctx-stat"><div class="ctx-val">' + (ctx.compact_count || 0) + '</div><div class="ctx-lbl">压缩次数</div></div>'
        + '<div class="ctx-stat"><div class="ctx-val">' + (ctx.subagent_count || 0) + '</div><div class="ctx-lbl">子 Agent</div></div>'
        + '</div>';
    }

    html += '</div>';
    this.mountEl.innerHTML = html;

    this.mountEl.querySelectorAll('[data-mtab]').forEach(btn => {
      btn.onclick = () => {
        this.subTab = btn.dataset.mtab;
        this.render();
        if (this.subTab === 'tasks') this.refresh(true);
      };
    });
    const refBtn = this.mountEl.querySelector('[data-mact="refresh"]');
    if (refBtn) refBtn.onclick = () => this.refresh(this.subTab === 'tasks');
    this.mountEl.querySelectorAll('[data-sub-cid]').forEach(btn => {
      btn.onclick = () => this.onOpenSubSession && this.onOpenSubSession({
        conversationId: btn.dataset.subCid,
        isMain: btn.dataset.subKind === 'main',
        title: btn.dataset.subTitle
      });
    });
    this.mountEl.querySelectorAll('[data-log-path]').forEach(btn => {
      btn.onclick = () => this.onPreviewFile && this.onPreviewFile(btn.dataset.logPath);
    });
  }
}

// Ctrl/Cmd+K Quick Switcher & Command Palette
export function openCommandPalette({ rootEl, store, actions }) {
  let query = '';
  let activeIdx = 0;
  let items = [];

  const buildItems = () => {
    const q = query.trim().toLowerCase();
    const list = [];

    const quickActions = [
      { kind: 'action', label: '+ 新建对话 / 终端', desc: '启动新 agy / claude / codex / shell 会话', badge: '操作', run: actions.newChat },
      { kind: 'action', label: '⌨ 开关右侧分屏终端', desc: '大屏边对话边看实时终端 (Ctrl+J)', badge: '工作台', run: actions.toggleTerm },
      { kind: 'action', label: '📊 打开 Monitor 监控面板', desc: '查看子 Agent、后台任务与 Context 用量', badge: '工作台', run: actions.openMonitor },
      { kind: 'action', label: '◧ 折叠 / 展开左侧会话栏', desc: '增大对话阅读视野 (Ctrl+B)', badge: '布局', run: actions.toggleSidebar },
      { kind: 'action', label: '🌗 切换浅色 / 深色主题', desc: '快速切换外观', badge: '外观', run: actions.toggleTheme },
      { kind: 'action', label: '⇄ 切换静态 / 动态会话排序', desc: '当前：' + (store.prefs.dynamicSort ? '动态排序' : '静态排序'), badge: '排序', run: actions.toggleSort }
    ];

    for (const t of store.stabilizer.sortTabs(store.tabs, store.prefs.dynamicSort)) {
      const sc = shortConvId(t.conversation_id);
      list.push({
        kind: t.has_agy ? 'tab' : 'term',
        label: (t.pinned ? '📌 ' : '') + (t.title || ('终端 #' + t.wt_pid)),
        desc: [sc, t.provider, t.cwd].filter(Boolean).join(' · '),
        badge: t.has_agy ? (t.run_state || 'idle') : '终端',
        run: () => actions.openTab(t)
      });
    }
    for (const c of store.stabilizer.sortHistory(store.conversations, store.prefs.dynamicSort).slice(0, 30)) {
      const sc = shortConvId(c.conversation_id);
      list.push({
        kind: 'hist',
        label: (c.pinned ? '📌 ' : '') + (c.title || sc || '历史对话'),
        desc: [sc, c.provider, c.preview].filter(Boolean).join(' · '),
        badge: '历史',
        run: () => actions.openHistory(c)
      });
    }
    list.push(...quickActions);

    items = q
      ? list.filter(x => (x.label + ' ' + x.desc + ' ' + x.badge).toLowerCase().includes(q)).slice(0, 24)
      : list.slice(0, 20);
    if (activeIdx >= items.length) activeIdx = Math.max(0, items.length - 1);
  };

  const close = () => {
    rootEl.classList.add('hidden');
    rootEl.innerHTML = '';
  };

  const renderList = () => {
    buildItems();
    const box = rootEl.querySelector('#paletteList');
    if (!box) return;
    if (!items.length) {
      box.innerHTML = '<div class="empty-hint" style="padding:18px">无匹配会话或指令</div>';
      return;
    }
    box.innerHTML = items.map((it, idx) =>
      '<button type="button" class="suggest-item' + (idx === activeIdx ? ' active' : '') + '" data-pal-idx="' + idx + '">'
      + '<div class="suggest-main"><div class="suggest-name">' + escapeHtml(it.label) + '</div>'
      + (it.desc ? '<div class="suggest-desc">' + escapeHtml(it.desc) + '</div>' : '')
      + '</div><span class="suggest-cat">' + escapeHtml(it.badge) + '</span></button>'
    ).join('');
    box.querySelectorAll('[data-pal-idx]').forEach(btn => {
      btn.onclick = () => {
        const chosen = items[Number(btn.dataset.palIdx)];
        close();
        if (chosen && chosen.run) chosen.run();
      };
    });
  };

  rootEl.innerHTML = '<div class="modal-card" style="max-width:580px">'
    + '<div class="modal-head" style="padding:10px 12px">'
    + '<input class="field-input" id="paletteInput" placeholder="快速跳转会话、#短码或执行操作...（↑↓ 选择，Enter 确认，Esc 关闭）" autocomplete="off">'
    + '</div>'
    + '<div class="suggest-list" id="paletteList" style="max-height:55vh"></div>'
    + '</div>';
  rootEl.classList.remove('hidden');

  const inp = rootEl.querySelector('#paletteInput');
  renderList();
  inp.focus();
  inp.oninput = () => { query = inp.value; activeIdx = 0; renderList(); };
  inp.onkeydown = e => {
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (items.length) { activeIdx = (activeIdx + 1) % items.length; renderList(); }
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (items.length) { activeIdx = (activeIdx - 1 + items.length) % items.length; renderList(); }
    } else if (e.key === 'Enter') {
      e.preventDefault();
      const chosen = items[activeIdx];
      close();
      if (chosen && chosen.run) chosen.run();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      close();
    }
  };
}
