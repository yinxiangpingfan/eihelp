'use strict';

const labels = new Map([
  ['kept', '待审核'], ['pending', '待发布'], ['approved', '已采纳'],
  ['rejected', '已弃用'], ['discarded', '去重丢弃'],
]);
const pageSize = 20;
const get = (id) => document.getElementById(id);
const filters = [...get('filters').querySelectorAll('button')];
const tbody = get('rows');
const selectPage = get('select-page');
const previous = get('previous');
const next = get('next');
const approve = get('approve');
const reject = get('reject');
const showPending = get('show-pending');
const retryList = get('retry-list');
const selection = new Set();
let status = 'kept';
let cursors = ['0'];
let rows = [];
let nextAfter = '';
let busy = false;
let listError = false;

function canSelect() {
  return status === 'kept' || status === 'pending';
}

async function request(path, options) {
  return fetch(path, { mode: 'same-origin', credentials: 'same-origin', ...options });
}

function updateControls() {
  const selectableRows = [...tbody.querySelectorAll('input[type="checkbox"]')];
  const count = selection.size;
  for (const box of selectableRows) {
    box.disabled = busy;
    box.checked = selection.has(box.value);
    box.closest('tr').classList.toggle('is-selected', box.checked);
  }
  const available = canSelect() ? rows.filter((row) => row.status === status).length : 0;
  selectPage.disabled = busy || available === 0;
  selectPage.checked = available > 0 && count === available;
  selectPage.indeterminate = count > 0 && count < available;
  get('selected').textContent = `已选 ${count} 条`;
  get('actions').hidden = !canSelect();
  get('select-column').hidden = !canSelect();
  approve.textContent = status === 'pending' ? '重试发布' : '采纳并发布';
  reject.hidden = status !== 'kept';
  approve.disabled = reject.disabled = busy || count === 0;
  previous.disabled = busy || cursors.length === 1;
  next.disabled = busy || !nextAfter;
  retryList.disabled = showPending.disabled = busy;
  for (const filter of filters) {
    filter.disabled = busy;
    filter.setAttribute('aria-pressed', String(filter.dataset.status === status));
  }
}

function renderRows() {
  const fragment = document.createDocumentFragment();
  for (const item of rows) {
    const row = get('review-row').content.cloneNode(true);
    const box = row.querySelector('input');
    if (canSelect() && item.status === status) {
      box.value = item.id;
      box.setAttribute('aria-label', `选择：${item.question}`);
    } else if (canSelect()) {
      box.remove();
    } else {
      box.closest('td').remove();
    }
    row.querySelector('[data-question]').textContent = item.question;
    row.querySelector('[data-answer]').textContent = item.answer;
    row.querySelector('[data-source]').textContent = item.source_ref || '无来源记录';
    row.querySelector('[data-batch]').textContent = `批次 ${item.batch_no}`;
    const state = row.querySelector('[data-state]');
    state.dataset.state = item.status;
    state.textContent = labels.get(item.status) || '未知状态';
    fragment.append(row);
  }
  tbody.replaceChildren(fragment);
}

function updateList() {
  const hasRows = rows.length > 0;
  get('results').setAttribute('aria-busy', String(busy));
  get('review-table').hidden = !hasRows;
  get('list-state').hidden = hasRows;
  retryList.hidden = !listError;
  get('list-message').textContent = busy ? '正在加载问答…' :
    listError ? '加载失败，请重试。' : `没有${labels.get(status)}的问答。`;
  get('range').textContent = hasRows ? `本页 ${rows.length} 条` : '';
  get('page-number').textContent = `第 ${cursors.length} 页`;
  updateControls();
}

async function readPage() {
  rows = [];
  nextAfter = '';
  listError = false;
  selection.clear();
  renderRows();
  updateList();
  try {
    for (;;) {
      const query = new URLSearchParams({ status, after: cursors.at(-1), limit: String(pageSize) });
      const response = await request(`/api/qa?${query}`);
      if (!response.ok) throw new Error('List request failed');
      const page = await response.json();
      if (!page.items.length && cursors.length > 1) {
        // The last page can disappear after all of its items have moved queues.
        cursors = ['0'];
        continue;
      }
      rows = page.items;
      nextAfter = page.next_after || '';
      renderRows();
      break;
    }
  } catch {
    rows = [];
    nextAfter = '';
    listError = true;
    renderRows();
  } finally {
    busy = false;
    updateList();
  }
}

function setFeedback(message = '', error = false, pendingLink = false) {
  const feedback = get('feedback');
  feedback.hidden = !message;
  feedback.classList.toggle('error', error);
  get('notice').textContent = error ? '' : message;
  get('action-error').textContent = error ? message : '';
  showPending.hidden = !pendingLink;
}

function movePage() {
  busy = true;
  setFeedback();
  return readPage();
}

function setStatus(nextStatus) {
  if (busy || nextStatus === status) return;
  status = nextStatus;
  cursors = ['0'];
  return movePage();
}

async function mutate(action) {
  if (busy || !selection.size || !canSelect() || (action === 'reject' && status !== 'kept')) return;
  if (action === 'reject' && !window.confirm(`弃用所选的 ${selection.size} 条问答？`)) return;
  busy = true;
  setFeedback();
  updateList();
  const publishing = action === 'approve';
  let updated = 0;
  try {
    const response = await request(`/api/qa/${action}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ids: [...selection] }),
    });
    ({ updated = 0 } = await response.json());
    if (response.status === 409) {
      setFeedback('所选条目的状态已变化，请重新选择。', true);
    } else if (response.ok) {
      setFeedback(updated ? `${publishing ? '已采纳并发布' : '已弃用'} ${updated} 条问答。` : '未更新问答，所选条目的状态可能已变化。');
    } else {
      throw new Error('Batch request failed');
    }
  } catch {
    const partial = updated > 0 ? `已处理 ${updated} 条。` : '';
    const message = publishing ? '发布未完成。待发布条目可以重试。' : '未能完成弃用，请刷新后再试。';
    setFeedback(partial + message, true, publishing && status === 'kept');
  }
  await readPage();
}

for (const filter of filters) {
  filter.addEventListener('click', () => setStatus(filter.dataset.status));
}
selectPage.addEventListener('change', () => {
  if (busy) return;
  selection.clear();
  if (selectPage.checked) {
    for (const item of rows) if (item.status === status) selection.add(item.id);
  }
  updateControls();
});
tbody.addEventListener('change', ({ target }) => {
  if (busy || !target.matches('input[type="checkbox"]')) return;
  if (target.checked) selection.add(target.value);
  else selection.delete(target.value);
  updateControls();
});
previous.addEventListener('click', () => {
  if (busy || cursors.length === 1) return;
  cursors.pop();
  return movePage();
});
next.addEventListener('click', () => {
  if (busy || !nextAfter) return;
  cursors.push(nextAfter);
  return movePage();
});
retryList.addEventListener('click', () => {
  if (busy) return;
  busy = true;
  return readPage();
});
showPending.addEventListener('click', () => setStatus('pending'));
approve.addEventListener('click', () => mutate('approve'));
reject.addEventListener('click', () => mutate('reject'));
movePage();
