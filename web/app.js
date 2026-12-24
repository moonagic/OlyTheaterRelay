(() => {
  "use strict";

  // ----- Base URL -----
  const baseURL = document.getElementById("base-url");
  if (baseURL) baseURL.textContent = location.origin;

  // ----- Health probe -----
  const pill = document.getElementById("status-pill");
  const statusText = document.getElementById("status-text");

  async function probeHealth() {
    const started = performance.now();
    try {
      const res = await fetch("/health", { cache: "no-store" });
      if (!res.ok) throw new Error("bad status");
      const data = await res.json();
      const latency = Math.round(performance.now() - started);
      const localNow = Date.now() / 1000;
      const offset = typeof data.ts === "number" ? data.ts - localNow : 0;
      const sign = offset >= 0 ? "+" : "";
      pill.dataset.state = "online";
      statusText.textContent = `在线 · ${latency} ms · 时钟偏移 ${sign}${offset.toFixed(2)} s`;
    } catch {
      pill.dataset.state = "offline";
      statusText.textContent = "离线 · 无法连接服务";
    }
  }

  if (pill && statusText) {
    probeHealth();
    setInterval(probeHealth, 15000);
  }

  // ----- Copy buttons -----
  async function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return;
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    document.execCommand("copy");
    document.body.removeChild(ta);
  }

  function flashCopied(el, label) {
    const prev = el.textContent;
    el.classList.add("is-copied");
    if (label) el.textContent = label;
    setTimeout(() => {
      el.classList.remove("is-copied");
      if (label) el.textContent = prev;
    }, 1400);
  }

  document.addEventListener("click", async (e) => {
    const btn = e.target.closest("[data-copy-target]");
    if (btn) {
      const target = document.getElementById(btn.dataset.copyTarget);
      if (!target) return;
      try {
        await copyText(target.textContent.trim());
        flashCopied(btn, "已复制");
      } catch {
        flashCopied(btn, "复制失败");
      }
      return;
    }
    const block = e.target.closest(".code-block[data-copyable]");
    if (block) {
      const code = block.querySelector("code");
      if (!code) return;
      try {
        await copyText(code.textContent);
        flashCopied(block);
      } catch {
        /* ignore */
      }
    }
  });

  // ----- Tabs -----
  const tabs = document.querySelectorAll(".tab");
  tabs.forEach((tab) => {
    tab.addEventListener("click", () => {
      const group = tab.closest(".code-panel");
      if (!group) return;
      group.querySelectorAll(".tab").forEach((t) => {
        const active = t === tab;
        t.classList.toggle("is-active", active);
        t.setAttribute("aria-selected", active ? "true" : "false");
      });
      group.querySelectorAll(".tab-panel").forEach((p) => {
        p.classList.toggle("is-active", p.dataset.panel === tab.dataset.tab);
      });
    });
  });

  // ----- Nav active state -----
  const navLinks = [...document.querySelectorAll(".nav a")];
  const sections = navLinks
    .map((a) => document.querySelector(a.getAttribute("href")))
    .filter(Boolean);

  if ("IntersectionObserver" in window && sections.length) {
    const observer = new IntersectionObserver(
      (entries) => {
        entries.forEach((entry) => {
          if (!entry.isIntersecting) return;
          navLinks.forEach((a) => {
            a.classList.toggle("is-active", a.getAttribute("href") === `#${entry.target.id}`);
          });
        });
      },
      { rootMargin: "-35% 0px -55% 0px", threshold: 0 }
    );
    sections.forEach((s) => observer.observe(s));
  }
})();
