/*
 * SPDX-License-Identifier: AGPL-3.0-or-later
 * app-m3.js —— M3「缓存」「挂载」两页交互（零依赖、零构建）。
 *
 * 为什么独立文件：Q4 裁决不建 web/src/*.tsx、不引入 React/Vite；index.html 的
 * 既有页签逻辑保持不变，本文件只通过 showTab 里预留的 m3OnTab/m3StopPolling
 * 钩子接入，复用主脚本的 api()/$/esc/fmtSize/fmtTime/showToast。
 *
 * 错误码入口：所有写操作失败时原样展示后端 envelope.code + message，
 * 并按 code 给出引导（424 装 WinFsp / 400 换盘符 / 409 重新确认 / 500 提交诊断）。
 */
"use strict";

const M3_PREFIX = "/api/v1";
const M3_CODES = {
  SYS_WINFSP_MISSING: "未检测到 WinFsp：请先安装 WinFsp 再挂载",
  SYS_MAX_MOUNTS: "映射盘数量已达上限（8 个）：先卸载不用的盘",
  PARAM_LETTER_IN_USE: "盘符已被占用或保留：换一个盘符",
  SYS_CONFIRM_REQUIRED: "该操作需要二次确认",
  SYS_CONFIRM_STALE: "影响面已变化：请重新预览并确认",
  SYS_UNMOUNT_STUCK: "卸载超时：重启程序后重试",
  SYS_NOT_BUILT: "当前构建不含 WinFsp 挂载能力，请使用 cgo 变体",
  SYS_DRIVER_UNAVAILABLE: "驱动暂不可用：稍后重试"
};

let m3Cache = { status: null, history: [], timer: null };
let m3Mounts = { rows: [], letters: null, timer: null };
let m3Evict = { token: "", challenge: null };

/** 把后端错误码翻译成一句引导（未知码原样回显 message）。 */
function m3Guide(code, message) {
  return M3_CODES[code] || message || code || "操作失败";
}

/** 统一错误出口：写入页面顶部的错误条，不弹 alert（避免阻塞自动化）。 */
function m3Error(target, err, code) {
  const el = $(target);
  if (el) el.innerHTML = `<div class="err-tip">${esc(m3Guide(code, err && err.message))}</div>`;
}

/* ---------- 缓存页 ---------- */

/** RateChart：canvas 折线，零依赖；values 是命中率序列（0..1）。 */
function RateChart(canvas, values) {
  if (!canvas || !canvas.getContext) return;
  const ctx = canvas.getContext("2d");
  const w = canvas.width, h = canvas.height;
  ctx.clearRect(0, 0, w, h);
  ctx.strokeStyle = "#374151"; ctx.lineWidth = 1;
  ctx.beginPath(); ctx.moveTo(0, h - 1); ctx.lineTo(w, h - 1); ctx.stroke();
  if (!values || values.length === 0) {
    ctx.fillStyle = "#9ca3af"; ctx.font = "12px sans-serif";
    ctx.fillText("暂无命中率数据", 8, h / 2);
    return;
  }
  const pts = values.slice(-60);
  ctx.strokeStyle = "#60a5fa"; ctx.lineWidth = 2; ctx.beginPath();
  pts.forEach((v, i) => {
    const x = pts.length === 1 ? w / 2 : (i / (pts.length - 1)) * (w - 8) + 4;
    const y = h - 4 - Math.max(0, Math.min(1, v)) * (h - 12);
    if (i === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y);
  });
  ctx.stroke();
}

/** 拉取缓存状态并渲染；每 5s 刷新一次。 */
async function loadM3Cache() {
  try {
    const st = await api("GET", "/cache/status");
    m3Cache.status = st;
    const rate = Number(st.hitRate7d || 0);
    m3Cache.history.push(rate);
    if (m3Cache.history.length > 120) m3Cache.history.shift();
    const main = $("#main");
    // 契约 perSyncRoot 项是 {syncRootId, usedBytes, limitBytes}（不是 bytes）；
    // files 是契约未声明的兼容扩充，缺失时显示 0 而不是 undefined。
    const perRoot = (st.perSyncRoot || []).map(r =>
      `<tr><td>${esc(r.syncRootId)}</td><td>${fmtSize(r.usedBytes)} / ${fmtSize(r.limitBytes)}</td><td>${r.files || 0}</td></tr>`).join("");
    const largest = (st.largest || []).map(r =>
      `<tr><td>${esc(r.path)}</td><td>${fmtSize(r.bytes)}</td></tr>`).join("");
    main.innerHTML = `
      <h2>缓存</h2>
      <div class="row" style="gap:16px;margin:10px 0">
        <div>已用 <b>${fmtSize(st.usedBytes)}</b> / ${fmtSize(st.limitBytes)}</div>
        <div>水位 <b>${esc(st.watermark || "normal")}</b></div>
        <div>策略 <b>${esc(st.policy || "hybrid")}</b></div>
        <div>条目 <b>${st.cachedFiles || 0}</b></div>
        <div>7 日命中率 <b>${(rate * 100).toFixed(1)}%</b></div>
      </div>
      <canvas id="m3-rate" width="720" height="120" style="max-width:100%;border:1px solid var(--line);border-radius:6px"></canvas>
      <div id="m3-cache-err"></div>
      <div class="row" style="margin:12px 0;gap:8px">
        <button onclick="openM3EvictDlg()">清理缓存…</button>
        <button class="ghost" onclick="m3HydrateSelected()">回源选中路径</button>
        <button class="ghost" onclick="m3ReleaseSelected()">脱水选中路径</button>
        <input id="m3-path" placeholder="/drive/account/path/file.txt" style="flex:1">
      </div>
      <h3>按同步盘</h3>
      <table><tr><th>同步盘</th><th>占用</th><th>文件数</th></tr>${perRoot || '<tr><td colspan="3" class="empty">无</td></tr>'}</table>
      <h3>最大条目</h3>
      <table><tr><th>路径</th><th>大小</th></tr>${largest || '<tr><td colspan="2" class="empty">无</td></tr>'}</table>`;
    RateChart($("#m3-rate"), m3Cache.history);
  } catch (e) {
    m3Error("#m3-cache-err", e, e && e.code);
  }
}

/** 清理缓存二次确认：先预览影响面 → 展示确认框 → 带 token 重放。 */
async function openM3EvictDlg() {
  try {
    const preview = await api("POST", "/cache/evict", { scope: "all", value: "" }).catch(err => {
      // 403 携带 challenge（api() 只抛 Error，需重取原始 envelope）。
      throw err;
    });
    void preview;
  } catch (_) { /* 走下面的原始 fetch 取 challenge */ }
  const res = await fetch(M3_PREFIX + "/cache/evict", {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-CSD-Request": "1" },
    body: JSON.stringify({ scope: "all", value: "" })
  });
  const env = await res.json();
  if (res.status !== 403 || !env.data || !env.data.confirmToken) {
    showToast(m3Guide(env.code, env.message));
    return;
  }
  m3Evict.token = env.data.confirmToken;
  m3Evict.challenge = env.data;
  const impact = env.data.impact || {};
  const sample = (impact.sample || []).map(s => `<li>${esc(s)}</li>`).join("");
  const dlg = document.createElement("dialog");
  dlg.id = "dlg-m3-evict";
  dlg.innerHTML = `
    <div style="min-width:420px;max-width:560px">
      <h2>确认清理缓存</h2>
      <p>${esc(env.data.reason || "即将淘汰选中的缓存内容并脱水对应占位文件")}</p>
      <p>影响 ${impact.files || 0} 个文件，约 ${fmtSize(impact.bytes || 0)}</p>
      <ul>${sample}</ul>
      <div class="row" style="justify-content:flex-end;gap:8px">
        <button class="ghost" onclick="document.getElementById('dlg-m3-evict').close()">取消</button>
        <button onclick="confirmM3Evict()">确认清理</button>
      </div>
    </div>`;
  document.body.appendChild(dlg);
  dlg.showModal();
}

/** 带 confirmToken 重放清理。 */
async function confirmM3Evict() {
  try {
    const res = await fetch(M3_PREFIX + "/cache/evict", {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-CSD-Request": "1" },
      body: JSON.stringify({ scope: "all", value: "", confirmToken: m3Evict.token })
    });
    const env = await res.json();
    const dlg = document.getElementById("dlg-m3-evict");
    if (dlg) { dlg.close(); dlg.remove(); }
    if (!res.ok) { showToast(m3Guide(env.code, env.message)); return; }
    showToast(`已清理 ${env.data.evicted || 0} 项，释放 ${fmtSize(env.data.freedBytes || 0)}`);
    loadM3Cache();
  } catch (e) { showToast("清理失败：" + (e && e.message)); }
}

/** 回源 / 脱水共用路径输入。 */
function m3SelectedPath() {
  const el = $("#m3-path");
  return el ? el.value.trim() : "";
}

async function m3HydrateSelected() {
  const p = m3SelectedPath();
  if (!p) { showToast("请先填写路径"); return; }
  try {
    const t = await api("POST", "/cache/hydrate", { path: p });
    showToast("回源任务 " + (t && t.taskId ? t.taskId : "已提交"));
  } catch (e) { showToast(m3Guide(e && e.code, e && e.message)); }
}

async function m3ReleaseSelected() {
  const p = m3SelectedPath();
  if (!p) { showToast("请先填写路径"); return; }
  try {
    const r = await api("POST", "/cache/release", { paths: [p] });
    showToast("已释放 " + fmtSize((r && r.freedBytes) || 0));
  } catch (e) { showToast(m3Guide(e && e.code, e && e.message)); }
}

/* ---------- 挂载页 ---------- */

/** 拉取映射盘列表与盘符视图；每 5s 刷新。 */
async function loadM3Mounts() {
  try {
    const [rows, letters] = await Promise.all([
      api("GET", "/mounts"), api("GET", "/mounts/letters")
    ]);
    m3Mounts.rows = rows || [];
    m3Mounts.letters = letters || { used: [], available: [] };
    const main = $("#main");
    const trs = m3Mounts.rows.map(m => `
      <tr>
        <td>${esc(m.driveLetter)}:</td>
        <td>${esc(m.accountId)}</td>
        <td>${esc(m.cloudPath)}</td>
        <td>${esc(m.mode)}</td>
        <td>${esc(m.state)}${m.errorCode ? " · " + esc(m.errorCode) : ""}</td>
        <td>
          <button class="ghost" onclick="m3Mount('${esc(m.id)}')">挂载</button>
          <button class="ghost" onclick="m3Unmount('${esc(m.id)}')">卸载</button>
          <button class="ghost" onclick="m3Delete('${esc(m.id)}')">删除</button>
        </td>
      </tr>`).join("");
    main.innerHTML = `
      <h2>映射盘</h2>
      <div id="m3-mounts-err"></div>
      <div class="row" style="margin:10px 0;gap:8px">
        <select id="m3-acc"></select>
        <input id="m3-cloud" placeholder="/drive/account/path">
        <input id="m3-letter" placeholder="盘符 Y" style="width:90px">
        <select id="m3-mode"><option value="rw">读写</option><option value="ro">只读</option></select>
        <button onclick="m3Create()">新建映射</button>
      </div>
      <p class="muted">可用盘符：${(m3Mounts.letters.available || []).slice(0, 8).join("、") || "无"}</p>
      <table><tr><th>盘符</th><th>账号</th><th>云端路径</th><th>模式</th><th>状态</th><th></th></tr>
        ${trs || '<tr><td colspan="6" class="empty">还没有映射盘</td></tr>'}</table>
      <p class="muted">未装 WinFsp 时挂载会返回 424；本默认构建（CGO_ENABLED=0）不含 FUSE 能力，需 cgo 变体。</p>`;
    // 账号下拉沿用主脚本已加载的 state.accounts。
    const accSel = $("#m3-acc");
    if (accSel) {
      const accs = (typeof state !== "undefined" && state.accounts) || [];
      accSel.innerHTML = accs.map(a => `<option value="${esc(a.id)}">${esc(a.alias)}</option>`).join("");
    }
  } catch (e) {
    m3Error("#m3-mounts-err", e, e && e.code);
  }
}

async function m3Create() {
  const acc = $("#m3-acc"), cloud = $("#m3-cloud"), letter = $("#m3-letter"), mode = $("#m3-mode");
  const body = {
    accountId: acc ? acc.value : "",
    cloudPath: cloud ? cloud.value.trim() : "",
    driveLetter: letter ? letter.value.trim().toUpperCase() : "",
    mode: mode ? mode.value : "rw"
  };
  try {
    await api("POST", "/mounts", body);
    showToast("映射已创建，点「挂载」生效");
    loadM3Mounts();
  } catch (e) { m3Error("#m3-mounts-err", e, e && e.code); }
}

async function m3Mount(id) {
  try {
    const t = await api("POST", `/mounts/${encodeURIComponent(id)}/mount`, {});
    showToast("挂载任务 " + (t && t.taskId ? t.taskId : "已提交"));
    loadM3Mounts();
  } catch (e) { m3Error("#m3-mounts-err", e, e && e.code); }
}

async function m3Unmount(id) {
  try {
    await api("POST", `/mounts/${encodeURIComponent(id)}/unmount`, {});
    showToast("已卸载（配置保留）");
    loadM3Mounts();
  } catch (e) { m3Error("#m3-mounts-err", e, e && e.code); }
}

async function m3Delete(id) {
  if (!window.confirm("删除映射盘配置？可同时清理其缓存。")) return;
  try {
    await api("DELETE", `/mounts/${encodeURIComponent(id)}?purgeCache=false`);
    showToast("映射配置已删除");
    loadM3Mounts();
  } catch (e) { m3Error("#m3-mounts-err", e, e && e.code); }
}

/* ---------- 与 index.html 的钩子 ---------- */

/** 由 showTab 调用：进入缓存/挂载页时加载数据并起轮询。 */
function m3OnTab(tab) {
  if (tab === "cache") { loadM3Cache(); m3Cache.timer = setInterval(loadM3Cache, 5000); }
  if (tab === "mounts") { loadM3Mounts(); m3Mounts.timer = setInterval(loadM3Mounts, 5000); }
}

/** 由 showTab 调用：离开页签时停掉上一页轮询。 */
function m3StopPolling() {
  if (m3Cache.timer) { clearInterval(m3Cache.timer); m3Cache.timer = null; }
  if (m3Mounts.timer) { clearInterval(m3Mounts.timer); m3Mounts.timer = null; }
}
