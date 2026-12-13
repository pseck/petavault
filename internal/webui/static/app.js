(() => {
  const state = {
    view: "drive",
    stats: null,
    s3Info: null,
    buckets: [],
    currentBucket: "",
    currentPrefix: "",
    objects: [],
    prefixes: [],
    searchQuery: "",
    planArtifacts: { script: "", systemd: "", compose: "" },
    activeArtifactTab: "script",
  };

  const $ = (id) => document.getElementById(id);

  function fmtBytes(bytes) {
    if (!bytes || bytes === 0) return "0 B";
    const units = ["B", "KB", "MB", "GB", "TB", "PB"];
    const i = Math.min(units.length - 1, Math.floor(Math.log(bytes) / Math.log(1000)));
    const val = bytes / Math.pow(1000, i);
    return `${val >= 100 ? val.toFixed(0) : val >= 10 ? val.toFixed(1) : val.toFixed(2)} ${units[i]}`;
  }

  function fmtNum(n) {
    return Number(n || 0).toLocaleString("en-US");
  }

  function fmtDate(iso) {
    if (!iso) return "—";
    const d = new Date(iso);
    return d.toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  }

  function escHtml(str) {
    return String(str).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  }

  let toastTimer;
  function showToast(msg) {
    const el = $("toast");
    el.textContent = msg;
    el.classList.remove("hidden");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.add("hidden"), 3200);
  }

  async function api(path, opts = {}) {
    const res = await fetch(path, opts);
    if (!res.ok) {
      let msg = res.statusText;
      try {
        const body = await res.json();
        if (body.error) msg = body.error;
      } catch (_) {}
      throw new Error(msg);
    }
    const ct = res.headers.get("content-type") || "";
    return ct.includes("application/json") ? res.json() : res.text();
  }

  // --- Navigation ---
  const viewTitles = {
    drive: "Cloud Drive",
    pool: "Storage Pool & Erasure Coding",
    planner: "1 PB Architecture Planner",
    s3: "S3 API & Share Links",
    activity: "Activity & Integrity Log",
  };

  function switchView(view) {
    state.view = view;
    $("page-title").textContent = viewTitles[view] || "PetaVault";
    document.querySelectorAll(".nav-item").forEach((b) => b.classList.toggle("active", b.dataset.view === view));
    document.querySelectorAll(".view").forEach((v) => v.classList.toggle("active", v.id === `view-${view}`));
    if (view === "planner") runPlan();
    if (view === "s3") loadShares();
    if (view === "activity") loadEvents();
  }

  document.querySelectorAll(".nav-item").forEach((btn) => {
    btn.addEventListener("click", () => switchView(btn.dataset.view));
  });

  // --- Pool Stats & Topbar ---
  async function loadStats() {
    const data = await api("/api/v1/stats");
    state.stats = data.stats;
    state.s3Info = data.s3;
    renderStats();
    renderS3Info();
  }

  function renderStats() {
    const s = state.stats;
    if (!s) return;

    $("sidebar-pool-name").textContent = s.pool_name;
    $("sidebar-cap-target").textContent = `${fmtNum(s.target_capacity_gb)} GB`;
    $("sidebar-logical-used").textContent = `${fmtBytes(s.logical_bytes)} logical`;
    $("sidebar-rs-badge").textContent = `RS ${s.data_shards}+${s.parity_shards}`;
    $("sidebar-cap-bar").style.width = `${Math.max(1.5, Math.min(100, s.used_percent_of_target))}%`;

    const dot = $("sidebar-health-dot");
    dot.className = `status-dot ${s.pool_health}`;
    const badge = $("topbar-health");
    badge.className = `health-badge ${s.pool_health}`;
    badge.textContent = s.pool_health;

    $("top-volumes").textContent = `${s.online_volumes}/${s.total_volumes}`;
    $("top-dedup").textContent = `${s.dedup_ratio.toFixed(2)}x`;
    $("top-comp").textContent = `${s.compression_ratio.toFixed(2)}x`;

    // Pool View KPIs
    $("kpi-usable").textContent = `${fmtNum(s.usable_capacity_gb)} GB`;
    $("kpi-raw").textContent = `${fmtNum(s.raw_capacity_gb)} GB raw across ${s.total_volumes} volumes`;
    $("kpi-logical").textContent = fmtBytes(s.logical_bytes);
    $("kpi-objects").textContent = `${fmtNum(s.object_count)} objects · ${fmtNum(s.chunk_count)} unique chunks`;
    $("kpi-physical").textContent = fmtBytes(s.physical_shard_bytes);
    $("kpi-savings").textContent = `Saved ${fmtBytes(s.dedup_saved_bytes)} via dedup · ${s.compression_ratio.toFixed(2)}x comp`;
    $("kpi-fault").textContent = `${s.fault_tolerance} Volumes`;
    $("kpi-efficiency").textContent = `RS ${s.data_shards}+${s.parity_shards} · ${s.storage_efficiency_pct.toFixed(1)}% efficiency`;

    // Stripe visualization
    const stripeEl = $("stripe-viz");
    let stripeHtml = "";
    for (let i = 0; i < s.data_shards; i++) {
      stripeHtml += `<div class="stripe-block data mono">Data D${i + 1}</div>`;
    }
    for (let p = 0; p < s.parity_shards; p++) {
      stripeHtml += `<div class="stripe-block parity mono">Parity P${p + 1}</div>`;
    }
    stripeEl.innerHTML = stripeHtml;

    // Volume Grid
    const grid = $("volume-grid");
    grid.innerHTML = s.volumes
      .map((v) => {
        const isOnline = v.status === "online";
        return `
          <div class="vol-card ${isOnline ? "" : "offline"}">
            <div class="vol-top">
              <span class="vol-id mono">${escHtml(v.id)}</span>
              <span class="vol-status ${escHtml(v.status)}">${escHtml(v.status)}</span>
            </div>
            <div class="vol-meta">
              <div>Quota: <strong class="mono">${fmtNum(v.quota_gb)} GB</strong> (${escHtml(v.tier)})</div>
              <div>Stored: <strong class="mono">${fmtBytes(v.physical_used_bytes)}</strong> · ${fmtNum(v.shard_count)} shards</div>
              <div class="vol-path mono" title="${escHtml(v.path)}">${escHtml(v.path)}</div>
            </div>
            <div class="vol-actions">
              <button class="btn ${isOnline ? "btn-danger" : "btn-primary"} btn-xs" data-vol-toggle="${escHtml(v.id)}" data-next="${isOnline ? "offline" : "online"}">
                ${isOnline ? "Take Offline" : "Bring Online"}
              </button>
              ${isOnline ? `<button class="btn btn-secondary btn-xs" data-vol-bitrot="${escHtml(v.id)}">Inject Bit-Rot</button>` : ""}
            </div>
          </div>`;
      })
      .join("");

    grid.querySelectorAll("[data-vol-toggle]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        try {
          await api(`/api/v1/volumes/${btn.dataset.volToggle}/status`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ status: btn.dataset.next }),
          });
          showToast(`Volume ${btn.dataset.volToggle} marked ${btn.dataset.next}`);
          await loadStats();
        } catch (err) {
          showToast(`Error: ${err.message}`);
        }
      });
    });

    grid.querySelectorAll("[data-vol-bitrot]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        try {
          const res = await api(`/api/v1/volumes/${btn.dataset.volBitrot}/bitrot`, { method: "POST" });
          showToast(res.message);
          renderOpsReport("warn", `<strong>Bit-Rot Simulated:</strong> ${escHtml(res.message)}. Click <em>Run Bit-Rot Scrub</em> to detect it or <em>Self-Heal Pool</em> to repair via Reed-Solomon.`);
        } catch (err) {
          showToast(err.message);
        }
      });
    });
  }

  function renderOpsReport(level, html) {
    const el = $("ops-report");
    el.className = `ops-report ${level}`;
    el.innerHTML = html;
    el.classList.remove("hidden");
  }

  // --- Buckets & Cloud Drive ---
  async function loadBuckets() {
    state.buckets = await api("/api/v1/buckets");
    if (!state.currentBucket && state.buckets.length > 0) {
      state.currentBucket = state.buckets[0].name;
    }
    if (state.currentBucket && !state.buckets.some((b) => b.name === state.currentBucket)) {
      state.currentBucket = state.buckets[0]?.name || "";
      state.currentPrefix = "";
    }
    renderBuckets();
    if (state.currentBucket) {
      await loadObjects();
    } else {
      $("files-tbody").innerHTML = `<tr><td colspan="6" class="empty-cell">Create a bucket to start storing files.</td></tr>`;
    }
  }

  function renderBuckets() {
    const el = $("bucket-list");
    el.innerHTML = state.buckets
      .map(
        (b) => `
      <button class="bucket-pill ${b.name === state.currentBucket ? "active" : ""}" data-bucket="${escHtml(b.name)}">
        ${escHtml(b.name)} <span class="mono" style="opacity:.7">(${b.object_count})</span>
      </button>`
      )
      .join("");
    el.querySelectorAll(".bucket-pill").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.currentBucket = btn.dataset.bucket;
        state.currentPrefix = "";
        renderBuckets();
        loadObjects();
      });
    });
  }

  async function loadObjects() {
    if (!state.currentBucket) return;
    const qs = new URLSearchParams({ prefix: state.currentPrefix, delimiter: "/" });
    const data = await api(`/api/v1/objects/${encodeURIComponent(state.currentBucket)}?${qs}`);
    state.objects = data.objects || [];
    state.prefixes = data.prefixes || [];
    renderBreadcrumbs();
    renderFiles();
  }

  function renderBreadcrumbs() {
    const el = $("drive-breadcrumbs");
    const parts = state.currentPrefix.split("/").filter(Boolean);
    let html = `<button class="crumb-btn" data-prefix="">${escHtml(state.currentBucket)}</button>`;
    let acc = "";
    for (const p of parts) {
      acc += `${p}/`;
      html += `<span>/</span><button class="crumb-btn" data-prefix="${escHtml(acc)}">${escHtml(p)}</button>`;
    }
    el.innerHTML = html;
    el.querySelectorAll(".crumb-btn").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.currentPrefix = btn.dataset.prefix;
        loadObjects();
      });
    });
  }

  function renderFiles() {
    const tbody = $("files-tbody");
    const q = state.searchQuery.trim().toLowerCase();

    const folders = state.prefixes.filter((p) => !q || p.toLowerCase().includes(q));
    const files = state.objects.filter((o) => {
      if (o.key === state.currentPrefix) return false;
      if (o.key.endsWith("/.keep")) return false;
      return !q || o.key.toLowerCase().includes(q);
    });

    if (folders.length === 0 && files.length === 0) {
      tbody.innerHTML = `<tr><td colspan="6" class="empty-cell">This folder is empty. Drop files above or click Upload Files.</td></tr>`;
      return;
    }

    let rows = "";
    for (const prefix of folders) {
      const name = prefix.slice(state.currentPrefix.length).replace(/\/$/, "");
      rows += `
        <tr>
          <td>
            <button class="file-link" data-open-folder="${escHtml(prefix)}">
              <span class="folder-tag">DIR</span>
              <span>${escHtml(name)}</span>
            </button>
          </td>
          <td class="mono">—</td>
          <td class="mono">—</td>
          <td><span class="type-tag">Folder</span></td>
          <td>—</td>
          <td class="col-actions">
            <button class="btn btn-secondary btn-xs" data-open-folder="${escHtml(prefix)}">Open</button>
          </td>
        </tr>`;
    }

    for (const obj of files) {
      const displayName = obj.key.slice(state.currentPrefix.length) || obj.key;
      const dlUrl = `/api/v1/objects/${encodeURIComponent(obj.bucket)}/${encodeURI(obj.key)}?download=1`;
      rows += `
        <tr>
          <td>
            <button class="file-link" data-preview-key="${escHtml(obj.key)}" data-preview-type="${escHtml(obj.content_type)}">
              <span>${escHtml(displayName)}</span>
            </button>
          </td>
          <td class="mono">${fmtBytes(obj.size)}</td>
          <td class="mono">${(obj.chunks || []).length}</td>
          <td><span class="type-tag">${escHtml(obj.content_type.split(";")[0])}</span></td>
          <td>${fmtDate(obj.updated_at)}</td>
          <td class="col-actions">
            <div class="row-actions">
              <a class="btn btn-secondary btn-xs" href="${dlUrl}" download>Download</a>
              <button class="btn btn-secondary btn-xs" data-share-key="${escHtml(obj.key)}">Share</button>
              <button class="btn btn-danger btn-xs" data-del-key="${escHtml(obj.key)}">Delete</button>
            </div>
          </td>
        </tr>`;
    }

    tbody.innerHTML = rows;

    tbody.querySelectorAll("[data-open-folder]").forEach((btn) => {
      btn.addEventListener("click", () => {
        state.currentPrefix = btn.dataset.openFolder;
        loadObjects();
      });
    });

    tbody.querySelectorAll("[data-preview-key]").forEach((btn) => {
      btn.addEventListener("click", () => openPreview(state.currentBucket, btn.dataset.previewKey, btn.dataset.previewType));
    });

    tbody.querySelectorAll("[data-share-key]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        try {
          const link = await api("/api/v1/shares", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ bucket: state.currentBucket, key: btn.dataset.shareKey, ttl_hours: 24 }),
          });
          const fullUrl = `${window.location.origin}/share/${link.token}`;
          await navigator.clipboard?.writeText(fullUrl).catch(() => {});
          showToast(`Share link copied (valid 24h): ${fullUrl}`);
        } catch (err) {
          showToast(`Share failed: ${err.message}`);
        }
      });
    });

    tbody.querySelectorAll("[data-del-key]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        if (!confirm(`Delete ${btn.dataset.delKey}?`)) return;
        try {
          await api(`/api/v1/objects/${encodeURIComponent(state.currentBucket)}/${encodeURI(btn.dataset.delKey)}`, { method: "DELETE" });
          showToast(`Deleted ${btn.dataset.delKey}`);
          await Promise.all([loadStats(), loadBuckets()]);
        } catch (err) {
          showToast(`Delete failed: ${err.message}`);
        }
      });
    });
  }

  async function openPreview(bucket, key, contentType) {
    const modal = $("preview-modal");
    const body = $("preview-body");
    const url = `/api/v1/objects/${encodeURIComponent(bucket)}/${encodeURI(key)}`;
    $("preview-title").textContent = `${bucket}/${key}`;
    $("preview-download").href = `${url}?download=1`;
    body.innerHTML = "Loading preview...";
    modal.classList.remove("hidden");

    if (contentType.startsWith("image/")) {
      body.innerHTML = `<img src="${url}" alt="${escHtml(key)}" />`;
      return;
    }
    if (contentType.startsWith("text/") || contentType.includes("json") || contentType.includes("xml") || contentType.includes("javascript")) {
      try {
        const res = await fetch(url);
        const text = await res.text();
        body.innerHTML = `<pre class="code-block mono">${escHtml(text.slice(0, 120000))}</pre>`;
      } catch (err) {
        body.textContent = `Preview unavailable: ${err.message}`;
      }
      return;
    }
    body.innerHTML = `<p>Binary object (${escHtml(contentType)}). Click <strong>Download</strong> above to stream it from the Reed-Solomon pool.</p>`;
  }

  $("btn-close-preview").addEventListener("click", () => $("preview-modal").classList.add("hidden"));
  $("preview-modal").addEventListener("click", (e) => {
    if (e.target.id === "preview-modal") $("preview-modal").classList.add("hidden");
  });

  // --- Uploads ---
  async function uploadFiles(fileList) {
    if (!state.currentBucket || !fileList.length) return;
    const progWrap = $("upload-progress");
    const progText = $("upload-progress-text");
    const progBar = $("upload-progress-bar");
    progWrap.classList.remove("hidden");

    for (let i = 0; i < fileList.length; i++) {
      const f = fileList[i];
      const key = `${state.currentPrefix}${f.name}`;
      progText.textContent = `Encoding & striping ${f.name} (${i + 1}/${fileList.length})...`;
      progBar.style.width = `${Math.round(((i + 0.3) / fileList.length) * 100)}%`;

      const fd = new FormData();
      fd.append("file", f);
      fd.append("key", key);
      try {
        await api(`/api/v1/upload/${encodeURIComponent(state.currentBucket)}`, { method: "POST", body: fd });
      } catch (err) {
        showToast(`Upload failed for ${f.name}: ${err.message}`);
      }
      progBar.style.width = `${Math.round(((i + 1) / fileList.length) * 100)}%`;
    }

    progWrap.classList.add("hidden");
    showToast(`Uploaded ${fileList.length} file(s) with erasure coding & deduplication`);
    await Promise.all([loadStats(), loadBuckets()]);
  }

  $("file-input").addEventListener("change", (e) => {
    if (e.target.files.length) uploadFiles(Array.from(e.target.files));
    e.target.value = "";
  });

  const dz = $("drive-dropzone");
  ["dragenter", "dragover"].forEach((ev) =>
    dz.addEventListener(ev, (e) => {
      e.preventDefault();
      dz.classList.add("dragover");
    })
  );
  ["dragleave", "drop"].forEach((ev) =>
    dz.addEventListener(ev, (e) => {
      e.preventDefault();
      dz.classList.remove("dragover");
    })
  );
  dz.addEventListener("drop", (e) => {
    const files = Array.from(e.dataTransfer.files || []);
    if (files.length) uploadFiles(files);
  });

  $("drive-search").addEventListener("input", (e) => {
    state.searchQuery = e.target.value;
    renderFiles();
  });

  $("btn-new-bucket").addEventListener("click", async () => {
    const name = prompt("New bucket name (lowercase letters, numbers, hyphens):");
    if (!name) return;
    try {
      await api("/api/v1/buckets", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: name.trim().toLowerCase() }),
      });
      state.currentBucket = name.trim().toLowerCase();
      state.currentPrefix = "";
      showToast(`Created bucket "${state.currentBucket}"`);
      await Promise.all([loadStats(), loadBuckets()]);
    } catch (err) {
      showToast(`Error: ${err.message}`);
    }
  });

  $("btn-new-folder").addEventListener("click", async () => {
    if (!state.currentBucket) return;
    const folder = prompt("Folder name:");
    if (!folder) return;
    const clean = folder.trim().replace(/^\/+|\/+$/g, "");
    if (!clean) return;
    const key = `${state.currentPrefix}${clean}/.keep`;
    const fd = new FormData();
    fd.append("file", new Blob([""], { type: "text/plain" }), ".keep");
    fd.append("key", key);
    try {
      await api(`/api/v1/upload/${encodeURIComponent(state.currentBucket)}`, { method: "POST", body: fd });
      showToast(`Created folder "${clean}/"`);
      await loadObjects();
    } catch (err) {
      showToast(`Error: ${err.message}`);
    }
  });

  // --- Pool Operations ---
  $("btn-add-volume").addEventListener("click", async () => {
    const quotaStr = prompt("Quota for new software volume in GB (e.g. 125000):", "125000");
    if (!quotaStr) return;
    const quotaGB = parseInt(quotaStr, 10) || 125000;
    try {
      const vol = await api("/api/v1/volumes", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ quota_gb: quotaGB, tier: "software" }),
      });
      showToast(`Added ${vol.id} (${fmtNum(vol.quota_gb)} GB quota)`);
      await loadStats();
    } catch (err) {
      showToast(`Error: ${err.message}`);
    }
  });

  $("btn-scrub").addEventListener("click", async () => {
    try {
      const rep = await api("/api/v1/pool/scrub", { method: "POST" });
      if (rep.healthy) {
        renderOpsReport("ok", `<strong>Bit-Rot Scrub Passed:</strong> Verified ${fmtNum(rep.shards_verified)} shards across ${fmtNum(rep.chunks_scanned)} chunks in ${rep.duration_ms} ms. Zero integrity issues.`);
      } else {
        renderOpsReport("warn", `<strong>Scrub Detected Issues:</strong> ${rep.corrupted_shards} corrupted, ${rep.missing_shards} missing, ${rep.offline_shards} offline shards (${rep.unrecoverable_chunks} unrecoverable). Click <em>Self-Heal Pool</em> to rebuild.`);
      }
      showToast(rep.healthy ? "Scrub passed: 100% healthy" : `Scrub found ${rep.issues.length} issue(s)`);
    } catch (err) {
      showToast(`Scrub error: ${err.message}`);
    }
  });

  $("btn-heal").addEventListener("click", async () => {
    try {
      const rep = await api("/api/v1/pool/heal", { method: "POST" });
      const level = rep.unrecoverable_chunks === 0 && !(rep.errors && rep.errors.length) ? "ok" : "warn";
      let msg = `<strong>Reed-Solomon Self-Heal Complete:</strong> Inspected ${rep.chunks_inspected} chunks, healed ${rep.chunks_healed}, rebuilt ${rep.shards_rebuilt} shard(s) (${rep.shards_relocated} relocated) in ${rep.duration_ms} ms.`;
      if (rep.errors && rep.errors.length) {
        msg += `<br/><span class="mono" style="font-size:12px">${escHtml(rep.errors[0])}</span>`;
      }
      renderOpsReport(level, msg);
      showToast(`Healed ${rep.shards_rebuilt} shard(s)`);
      await loadStats();
    } catch (err) {
      showToast(`Heal error: ${err.message}`);
    }
  });

  // --- 1 PB Planner ---
  async function runPlan() {
    const [k, m] = $("plan-profile").value.split(":").map(Number);
    const payload = {
      target_usable_gb: parseInt($("plan-capacity").value, 10) || 1000000,
      data_shards: k,
      parity_shards: m,
      drive_size_gb: parseInt($("plan-drive").value, 10) || 0,
      chunk_size_mb: parseInt($("plan-chunk").value, 10) || 4,
      expected_dedup_ratio: parseFloat($("plan-dedup").value) || 1.35,
      expected_comp_ratio: parseFloat($("plan-comp").value) || 1.25,
    };
    const data = await api("/api/v1/plan", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    const p = data.plan;
    state.planArtifacts = {
      script: data.provision_script,
      systemd: data.systemd_unit,
      compose: data.docker_compose,
    };

    $("plan-metrics").innerHTML = `
      <div class="plan-stat"><div class="plan-stat-label">Target Usable</div><div class="plan-stat-val mono">${fmtNum(p.target_usable_gb)} GB (${p.target_usable_pb.toFixed(2)} PB)</div></div>
      <div class="plan-stat"><div class="plan-stat-label">Effective Logical (Dedup+Comp)</div><div class="plan-stat-val mono">${fmtNum(p.effective_logical_gb)} GB (${p.effective_logical_pb.toFixed(2)} PB)</div></div>
      <div class="plan-stat"><div class="plan-stat-label">Raw Storage Required</div><div class="plan-stat-val mono">${fmtNum(p.raw_required_gb)} GB (${p.storage_efficiency_pct.toFixed(1)}% eff.)</div></div>
      <div class="plan-stat"><div class="plan-stat-label">Software Volumes</div><div class="plan-stat-val mono">${p.recommended_volumes} × ${fmtNum(p.per_volume_quota_gb)} GB</div></div>
      <div class="plan-stat"><div class="plan-stat-label">Estimated Durability</div><div class="plan-stat-val">${escHtml(p.durability_estimate)}</div></div>
      <div class="plan-stat"><div class="plan-stat-label">Metadata RAM / Rebuild</div><div class="plan-stat-val mono">${p.estimated_metadata_ram_gb} GB RAM · ~${p.estimated_rebuild_hours}h</div></div>
    `;

    $("plan-notes").innerHTML = p.notes.map((n) => `<li>${escHtml(n)}</li>`).join("");
    renderActiveArtifact();
  }

  function renderActiveArtifact() {
    $("artifact-code").textContent = state.planArtifacts[state.activeArtifactTab] || "";
  }

  $("planner-form").addEventListener("submit", (e) => {
    e.preventDefault();
    runPlan();
  });

  document.querySelectorAll(".chip[data-cap]").forEach((chip) => {
    chip.addEventListener("click", () => {
      $("plan-capacity").value = chip.dataset.cap;
      runPlan();
    });
  });

  document.querySelectorAll("#artifact-tabs .tab-btn").forEach((btn) => {
    btn.addEventListener("click", () => {
      state.activeArtifactTab = btn.dataset.tab;
      document.querySelectorAll("#artifact-tabs .tab-btn").forEach((b) => b.classList.toggle("active", b === btn));
      renderActiveArtifact();
    });
  });

  $("btn-copy-artifact").addEventListener("click", async () => {
    await navigator.clipboard?.writeText(state.planArtifacts[state.activeArtifactTab] || "");
    showToast("Copied deployment artifact to clipboard");
  });

  $("btn-download-artifact").addEventListener("click", () => {
    const filenames = { script: "provision-volumes.sh", systemd: "petavault.service", compose: "docker-compose.yml" };
    const blob = new Blob([state.planArtifacts[state.activeArtifactTab] || ""], { type: "text/plain" });
    const a = document.createElement("a");
    a.href = URL.createObjectURL(blob);
    a.download = filenames[state.activeArtifactTab];
    a.click();
    URL.revokeObjectURL(a.href);
  });

  // --- S3 Info & Shares ---
  function renderS3Info() {
    if (!state.s3Info) return;
    const ep = state.s3Info.endpoint_url;
    $("s3-endpoint-val").textContent = ep;
    $("s3-ak-val").textContent = state.s3Info.access_key;
    $("s3-sk-val").textContent = state.s3Info.secret_key;

    $("snippet-aws").textContent = `export AWS_ACCESS_KEY_ID="${state.s3Info.access_key}"
export AWS_SECRET_ACCESS_KEY="${state.s3Info.secret_key}"

aws --endpoint-url ${ep} s3 ls
aws --endpoint-url ${ep} s3 cp ./backup.tar.gz s3://drive/backups/backup.tar.gz`;

    $("snippet-boto").textContent = `import boto3

s3 = boto3.client(
    "s3",
    endpoint_url="${ep}",
    aws_access_key_id="${state.s3Info.access_key}",
    aws_secret_access_key="${state.s3Info.secret_key}",
)
print([b["Name"] for b in s3.list_buckets()["Buckets"]])`;
  }

  document.querySelectorAll("[data-copy]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const val = $(btn.dataset.copy).textContent;
      await navigator.clipboard?.writeText(val);
      showToast("Copied to clipboard");
    });
  });

  async function loadShares() {
    const shares = await api("/api/v1/shares");
    const tbody = $("shares-tbody");
    if (!shares.length) {
      tbody.innerHTML = `<tr><td colspan="5" class="empty-cell">No active share links. Click Share on any file in Cloud Drive.</td></tr>`;
      return;
    }
    tbody.innerHTML = shares
      .map((s) => {
        const url = `${window.location.origin}/share/${s.token}`;
        return `
          <tr>
            <td class="mono">${escHtml(s.bucket)}/${escHtml(s.key)}</td>
            <td class="mono"><a href="${url}" target="_blank">${escHtml(url)}</a></td>
            <td class="mono">${s.downloads}</td>
            <td>${fmtDate(s.expires_at)}</td>
            <td class="col-actions">
              <button class="btn btn-danger btn-xs" data-revoke="${escHtml(s.token)}">Revoke</button>
            </td>
          </tr>`;
      })
      .join("");
    tbody.querySelectorAll("[data-revoke]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        await api(`/api/v1/shares/${btn.dataset.revoke}`, { method: "DELETE" });
        showToast("Share link revoked");
        loadShares();
      });
    });
  }

  // --- Activity Log ---
  async function loadEvents() {
    const events = await api("/api/v1/events");
    const el = $("event-list");
    if (!events.length) {
      el.innerHTML = `<div class="empty-cell">No events recorded yet.</div>`;
      return;
    }
    el.innerHTML = events
      .map(
        (ev) => `
      <div class="event-row">
        <div>
          <span class="event-kind mono">${escHtml(ev.kind)}</span>
          <span>${escHtml(ev.message)}</span>
        </div>
        <span class="event-time mono">${fmtDate(ev.timestamp)}</span>
      </div>`
      )
      .join("");
  }

  $("btn-refresh").addEventListener("click", async () => {
    await Promise.all([loadStats(), loadBuckets()]);
    if (state.view === "s3") await loadShares();
    if (state.view === "activity") await loadEvents();
    showToast("Refreshed pool telemetry");
  });

  // Initial boot
  Promise.all([loadStats(), loadBuckets()]).catch((err) => showToast(`Init error: ${err.message}`));
})();
