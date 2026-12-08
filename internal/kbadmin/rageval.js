(() => {
  const STRATEGIES = ['vector', 'bm25', 'hybrid', 'hybrid_rerank'];
  const STRAT_LABEL = { vector: '纯向量', bm25: '纯 BM25', hybrid: '混合 (RRF)', hybrid_rerank: '混合 + Rerank' };
  const BUCKETS = ['A_policy', 'B_model', 'C_colloquial', 'E_multi', 'overall'];
  const BUCKET_LABEL = { A_policy: '政策类 (A)', B_model: '型号类 (B)', C_colloquial: '口语类 (C)', E_multi: '跨文档 (E)', overall: '总体' };

  let currentStatus = '';
  let currentPage = 1;
  const pageSize = 20;

  function fmt(v) { return typeof v === 'number' ? (v * 100).toFixed(1) + '%' : '-'; }
  function fmtNum(v) { return typeof v === 'number' ? v.toFixed(3) : '-'; }

  function renderTable(tableEl, data, cellFn) {
    tableEl.textContent = '';
    const thead = document.createElement('thead');
    const hr = document.createElement('tr');
    const th0 = document.createElement('th'); th0.textContent = '检索策略'; hr.appendChild(th0);
    for (const b of BUCKETS) {
      const th = document.createElement('th'); th.textContent = BUCKET_LABEL[b] || b; hr.appendChild(th);
    }
    thead.appendChild(hr);
    tableEl.appendChild(thead);

    const tbody = document.createElement('tbody');
    for (const s of STRATEGIES) {
      const tr = document.createElement('tr');
      const td0 = document.createElement('td'); td0.textContent = STRAT_LABEL[s] || s; tr.appendChild(td0);
      const row = (data && data[s]) || {};
      for (const b of BUCKETS) {
        const td = document.createElement('td');
        td.textContent = cellFn(row[b]);
        tr.appendChild(td);
      }
      tbody.appendChild(tr);
    }
    tableEl.appendChild(tbody);
  }

  function addKPI(container, label, value) {
    const card = document.createElement('div');
    card.className = 'kpi';
    const l = document.createElement('div'); l.className = 'label'; l.textContent = label;
    const v = document.createElement('div'); v.className = 'val'; v.textContent = value;
    card.appendChild(l); card.appendChild(v);
    container.appendChild(card);
  }

  async function loadOverview() {
    const metaEl = document.getElementById('report-meta');
    const emptyEl = document.getElementById('report-empty');
    const bodyEl = document.getElementById('report-body');
    try {
      const res = await fetch('/api/rag-eval/overview');
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        metaEl.textContent = '加载失败 (HTTP ' + res.status + ')';
        emptyEl.textContent = data.error || '无法读取评估报告';
        emptyEl.hidden = false;
        bodyEl.hidden = true;
        return;
      }
      if (!data.present) {
        metaEl.textContent = '暂无产物';
        emptyEl.textContent = data.hint || '尚未生成报告';
        emptyEl.hidden = false;
        bodyEl.hidden = true;
        return;
      }
      const r = data.report;
      metaEl.textContent = `生成时间 ${r.meta.generated_at} · 样本 ${r.meta.total_samples} 题（可答 ${r.meta.graded_samples} / 应拒 ${r.meta.absent_samples}）`;
      emptyEl.hidden = true;
      bodyEl.hidden = false;

      const kpiRow = document.getElementById('kpi-row');
      kpiRow.textContent = '';
      const hr = r.retrieval && r.retrieval.hybrid_rerank && r.retrieval.hybrid_rerank.overall;
      addKPI(kpiRow, 'Hybrid+Rerank Recall@5', hr ? fmt(hr.recall) : '-');
      addKPI(kpiRow, 'Hybrid+Rerank MRR', hr ? fmtNum(hr.mrr) : '-');
      if (r.generation) {
        addKPI(kpiRow, 'Faithfulness 忠实率', fmt(r.generation.faithfulness.rate));
        addKPI(kpiRow, 'D 桶库外拒答率', fmt(r.generation.refusal.rate));
      } else {
        addKPI(kpiRow, '生成段状态', '已跳过 (--skip-gen)');
      }

      renderTable(document.getElementById('tbl-retrieval'), r.retrieval, m => m ? `${fmt(m.recall)} / ${fmtNum(m.mrr)}` : '-');
      renderTable(document.getElementById('tbl-evcov'), r.evidence_coverage, m => m ? fmt(m.coverage) : '-');
      const genSec = document.getElementById('gen-section');
      if (r.generation && r.generation.answer_coverage) {
        genSec.hidden = false;
        renderTable(document.getElementById('tbl-anscov'), r.generation.answer_coverage, m => m ? fmt(m.coverage) : '-');
      } else {
        genSec.hidden = true;
      }
    } catch (e) {
      metaEl.textContent = '加载失败';
      emptyEl.textContent = String(e);
      emptyEl.hidden = false;
    }
  }

  function statusClass(s) {
    if (s === '已解决') return 'resolved';
    if (s === '无需解决') return 'wontfix';
    return 'unresolved';
  }

  function renderCases(data) {
    const listEl = document.getElementById('cases-list');
    const msgEl = document.getElementById('cases-msg');
    const pager = document.getElementById('pager');
    const counts = data.counts || {};
    const totalAll = (counts['未解决'] || 0) + (counts['已解决'] || 0) + (counts['无需解决'] || 0);
    document.querySelectorAll('#case-tabs button').forEach(btn => {
      const st = btn.dataset.status;
      if (!st) btn.textContent = `全部 (${totalAll})`;
      else btn.textContent = `${st} (${counts[st] || 0})`;
    });
    listEl.textContent = '';
    if (!data.items || data.items.length === 0) {
      msgEl.textContent = '当前筛选下没有编造个案记录。';
      pager.hidden = true;
      return;
    }
    msgEl.textContent = `共 ${data.total} 条记录`;
    for (const item of data.items) {
      const card = document.createElement('article');
      card.className = 'case-card';

      const top = document.createElement('div');
      top.className = 'case-top';
      const badges = document.createElement('div');
      badges.className = 'badges';
      const bId = document.createElement('span'); bId.className = 'badge'; bId.textContent = `${item.eval_id} · ${item.bucket}`;
      const bSt = document.createElement('span'); bSt.className = 'badge ' + statusClass(item.status); bSt.textContent = item.status;
      const bSeen = document.createElement('span'); bSeen.className = 'muted'; bSeen.textContent = `累计出现 ${item.seen_count} 次`;
      badges.appendChild(bId); badges.appendChild(bSt);
      if (item.relapsed) {
        const bRel = document.createElement('span'); bRel.className = 'badge relapsed'; bRel.textContent = '复发';
        badges.appendChild(bRel);
      }
      badges.appendChild(bSeen);
      top.appendChild(badges);
      card.appendChild(top);

      const qDiv = document.createElement('div'); qDiv.className = 'case-block';
      qDiv.innerHTML = '<strong>问题：</strong>'; qDiv.appendChild(document.createTextNode(item.query));
      card.appendChild(qDiv);

      const rDiv = document.createElement('div'); rDiv.className = 'case-block reason-text';
      rDiv.innerHTML = '<strong>裁判理由：</strong>'; rDiv.appendChild(document.createTextNode(item.reason));
      card.appendChild(rDiv);

      const aDiv = document.createElement('div'); aDiv.className = 'case-block';
      aDiv.innerHTML = '<strong>被判编造的答案：</strong>';
      const ansBody = document.createElement('div'); ansBody.className = 'answer-text'; ansBody.textContent = item.answer;
      aDiv.appendChild(ansBody);
      card.appendChild(aDiv);

      if (item.resolution) {
        const resDiv = document.createElement('div'); resDiv.className = 'case-block muted';
        resDiv.innerHTML = '<strong>处置说明：</strong>'; resDiv.appendChild(document.createTextNode(item.resolution));
        card.appendChild(resDiv);
      }

      if (Array.isArray(item.citations) && item.citations.length > 0) {
        const det = document.createElement('details'); det.className = 'cites';
        const sum = document.createElement('summary'); sum.textContent = `查看当轮喂给模型的 ${item.citations.length} 条完整证据快照`;
        det.appendChild(sum);
        for (const c of item.citations) {
          const ci = document.createElement('div'); ci.className = 'cite-item';
          ci.textContent = `[${c.n}] ${c.section_path || ''} · ${c.question || ''}\n${c.answer || ''}`;
          det.appendChild(ci);
        }
        card.appendChild(det);
      }

      const bar = document.createElement('div'); bar.className = 'resolve-bar';
      const inp = document.createElement('input');
      inp.type = 'text'; inp.maxLength = 300;
      inp.placeholder = '填写处置说明（标已解决/无需解决必填）';
      inp.value = item.resolution || '';
      const errEl = document.createElement('div'); errEl.className = 'resolve-err';
      const mkBtn = (label, targetStatus, primary) => {
        const btn = document.createElement('button');
        btn.type = 'button';
        btn.textContent = label;
        if (primary) btn.className = 'primary';
        btn.addEventListener('click', async () => {
          errEl.textContent = '';
          const allBtns = bar.querySelectorAll('button');
          allBtns.forEach(b => { b.disabled = true; });
          try {
            const resp = await fetch(`/api/rag-eval/faith-cases/${item.id}/status`, {
              method: 'POST',
              headers: { 'Content-Type': 'application/json' },
              body: JSON.stringify({ status: targetStatus, resolution: inp.value.trim() }),
            });
            const body = await resp.json().catch(() => ({}));
            if (!resp.ok) { errEl.textContent = body.error || ('更新失败 (HTTP ' + resp.status + ')'); return; }
            loadCases();
          } catch (e) { errEl.textContent = String(e); }
          finally { allBtns.forEach(b => { b.disabled = false; }); }
        });
        return btn;
      };
      bar.appendChild(inp);
      bar.appendChild(mkBtn('标为已解决', '已解决', true));
      bar.appendChild(mkBtn('无需解决', '无需解决', false));
      bar.appendChild(mkBtn('退回未解决', '未解决', false));
      bar.appendChild(errEl);
      card.appendChild(bar);
      listEl.appendChild(card);
    }

    const totalPages = Math.max(1, Math.ceil((data.total || 0) / pageSize));
    pager.hidden = totalPages <= 1;
    document.getElementById('page-info').textContent = `第 ${currentPage} / ${totalPages} 页`;
    document.getElementById('prev-page').disabled = currentPage <= 1;
    document.getElementById('next-page').disabled = currentPage >= totalPages;
  }

  async function loadCases() {
    const msgEl = document.getElementById('cases-msg');
    const qs = new URLSearchParams({ page: String(currentPage), size: String(pageSize) });
    if (currentStatus) qs.set('status', currentStatus);
    try {
      const res = await fetch('/api/rag-eval/faith-cases?' + qs.toString());
      const body = await res.json().catch(() => ({}));
      if (!res.ok) { msgEl.textContent = body.error || ('加载失败 (HTTP ' + res.status + ')'); return; }
      renderCases(body);
    } catch (e) {
      msgEl.textContent = '加载失败：' + String(e);
    }
  }

  document.getElementById('case-tabs').addEventListener('click', (e) => {
    const btn = e.target.closest('button[data-status]');
    if (!btn) return;
    currentStatus = btn.dataset.status;
    currentPage = 1;
    document.querySelectorAll('#case-tabs button').forEach(b => b.classList.toggle('active', b === btn));
    loadCases();
  });
  document.getElementById('prev-page').addEventListener('click', () => { if (currentPage > 1) { currentPage--; loadCases(); } });
  document.getElementById('next-page').addEventListener('click', () => { currentPage++; loadCases(); });

  loadOverview();
  loadCases();
})();
