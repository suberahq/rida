// The spike's measurement run. Started by RIDA_BENCH=1; it drives the real
// Workspace against the compose database, measures the three acceptance
// scenarios and hands the numbers to Go, which writes them to a file.
import { api, onProgress, type Progress, type SessionInfo } from "./api";
import { verticalWindow } from "./grid/Grid";
import type { WorkspaceHandle } from "./Workspace";

type Log = (line: string) => void;

const nextFrame = () => new Promise<number>((r) => requestAnimationFrame(r));
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

interface FrameStats {
  frames: number;
  p50Ms: number;
  p95Ms: number;
  p99Ms: number;
  maxMs: number;
  /** Frames longer than 1.5 refresh intervals of the idle baseline. */
  droppedFrames: number;
  /** Frames where some row on screen was still loading. */
  framesWithLoadingRows: number;
}

function stats(intervals: number[], baseline: number, loading = 0): FrameStats {
  const s = [...intervals].sort((a, b) => a - b);
  const q = (p: number) => round(s[Math.min(s.length - 1, Math.floor(p * s.length))] ?? 0);
  return {
    frames: s.length,
    p50Ms: q(0.5),
    p95Ms: q(0.95),
    p99Ms: q(0.99),
    maxMs: round(s[s.length - 1] ?? 0),
    droppedFrames: s.filter((d) => d > baseline * 1.5).length,
    framesWithLoadingRows: loading,
  };
}

const round = (n: number) => Math.round(n * 100) / 100;

async function idleFrames(ms: number): Promise<number[]> {
  const out: number[] = [];
  let last = await nextFrame();
  const end = last + ms;
  while (last < end) {
    const t = await nextFrame();
    out.push(t - last);
    last = t;
  }
  return out;
}

interface MemSample {
  atMs: number;
  goHeapMiB: number;
  jsHeapMiB: number | null;
  domNodes: number;
  webviewCachedRows: number;
}

async function sampleMemory(ws: WorkspaceHandle, t0: number): Promise<MemSample> {
  const go = await api.bench.GoMemory();
  const mem = (performance as unknown as { memory?: { usedJSHeapSize: number } }).memory;
  return {
    atMs: Math.round(performance.now() - t0),
    goHeapMiB: round(go.heapInuseMiB),
    jsHeapMiB: mem ? round(mem.usedJSHeapSize / (1 << 20)) : null,
    domNodes: document.getElementsByTagName("*").length,
    webviewCachedRows: ws.cache()?.stats.cachedRows ?? 0,
  };
}

/**
 * Scrolls by calling step(frameIndex, elapsedMs) every frame until it returns
 * false, recording frame intervals and frames that showed loading rows.
 */
async function scrollRun(
  ws: WorkspaceHandle,
  baseline: number,
  mem: MemSample[],
  t0: number,
  step: (el: HTMLDivElement, elapsed: number) => boolean,
): Promise<FrameStats> {
  const el = ws.scroller()!;
  const cache = ws.cache()!;
  const rowCount = ws.progress()?.rows ?? 0;
  const intervals: number[] = [];
  let loading = 0;
  let nextSample = 0;
  const start = await nextFrame();
  let last = start;
  for (;;) {
    const now = await nextFrame();
    intervals.push(now - last);
    last = now;
    const w = verticalWindow(el.scrollTop, el.clientHeight, rowCount);
    for (let i = w.firstVisible; i < w.lastVisible; i++) {
      if (cache.get(i) === undefined) {
        loading++;
        break;
      }
    }
    if (now - start >= nextSample) {
      nextSample += 1000;
      sampleMemory(ws, t0).then((s) => mem.push(s));
    }
    if (!step(el, now - start)) break;
  }
  return stats(intervals, baseline, loading);
}

/** Runs sql on a session outside the workspace and returns its first cell. */
async function scalar(sessionId: string, sql: string): Promise<string | null> {
  let resolve!: (p: Progress) => void;
  const done = new Promise<Progress>((r) => (resolve = r));
  let id = "";
  const early: Progress[] = [];
  const off = onProgress((p) => {
    if (p.state === "running") return;
    if (id === "") early.push(p);
    else if (p.queryId === id) resolve(p);
  });
  id = await api.run(sessionId, sql);
  const e = early.find((p) => p.queryId === id);
  if (e) resolve(e);
  const p = await done;
  off();
  const rows = await api.rows(id, 0, 1);
  await api.close(id);
  if (p.state !== "done") throw new Error(`probe ${p.state}: ${p.error}`);
  return rows[0]?.[0] ?? null;
}

export async function runBench(ws: WorkspaceHandle, session: SessionInfo, log: Log) {
  const results: Record<string, unknown> = {
    userAgent: navigator.userAgent,
    devicePixelRatio: window.devicePixelRatio,
    window: { width: window.innerWidth, height: window.innerHeight },
    serverVersion: session.serverVersion,
  };
  const t0 = performance.now();
  try {
    const idle = await idleFrames(1000);
    const baseline = stats(idle, 1000).p50Ms;
    results.refreshIntervalMs = baseline;
    log(`refresh interval ${baseline} ms`);

    // 1. First rows and streaming.
    const firstRuns: number[] = [];
    let total: Progress | null = null;
    for (let i = 0; i < 3; i++) {
      const { firstRows } = await ws.run("SELECT * FROM big_table");
      firstRuns.push(round(await firstRows));
      total = await ws.waitEnd();
      log(`first rows ${firstRuns[i]} ms; all ${total.rows} rows in ${Math.round(total.elapsedMs)} ms`);
    }
    results.firstRowsMs = firstRuns;
    results.allRowsMs = round(total!.elapsedMs);
    results.rows = total!.rows;
    await sleep(300);

    // 2. Scrolling, with memory sampled throughout.
    const mem: MemSample[] = [await sampleMemory(ws, t0)];
    const el = ws.scroller()!;
    const maxTop = () => el.scrollHeight - el.clientHeight;

    // Three passes over the whole result (down, up, down), 10 s each, so
    // memory has to stay flat while the same rows are fetched again.
    log("scroll: drag the scrollbar end to end three times, 10 s per pass");
    el.scrollTop = 0;
    results.scrollDrag = await scrollRun(ws, baseline, mem, t0, (e, t) => {
      const pass = Math.floor(t / 10000);
      const f = (t % 10000) / 10000;
      e.scrollTop = (pass % 2 === 0 ? f : 1 - f) * maxTop();
      return t < 30000;
    });

    log("scroll: wheel at 40 px per frame for 5 s, from the middle");
    el.scrollTop = maxTop() / 2;
    await sleep(300);
    results.scrollWheel = await scrollRun(ws, baseline, mem, t0, (e, t) => {
      e.scrollTop += 40;
      return t < 5000;
    });

    log("scroll: 30 random jumps");
    const jumps: number[] = [];
    const cache = ws.cache()!;
    const rowCount = ws.progress()!.rows;
    for (let i = 0; i < 30; i++) {
      el.scrollTop = Math.random() * maxTop();
      const start = performance.now();
      for (;;) {
        await nextFrame();
        const w = verticalWindow(el.scrollTop, el.clientHeight, rowCount);
        let ready = true;
        for (let r = w.firstVisible; r < w.lastVisible && ready; r++) ready = cache.get(r) !== undefined;
        if (ready) break;
      }
      jumps.push(performance.now() - start);
    }
    results.jumpToRowsVisibleMs = stats(jumps, 1000);
    mem.push(await sampleMemory(ws, t0));
    results.memory = mem.sort((a, b) => a.atMs - b.atMs);
    results.fetch = {
      count: cache.stats.fetches,
      ...stats(cache.stats.fetchMs, 1000),
    };

    // 3. Cancel.
    log("cancel: SELECT pg_sleep(60)");
    const probe = await api.bench.Connect();
    const activity = `SELECT coalesce((SELECT state FROM pg_stat_activity WHERE pid = ${session.processId}), 'gone')`;
    await ws.run("SELECT pg_sleep(60)");
    await sleep(1000);
    const before = await scalar(probe.id, activity);
    const cancelMs = round(await ws.cancel());
    const after = await scalar(probe.id, activity);
    results.cancel = { ms: cancelMs, backendBefore: before, backendAfter: after };
    log(`cancel ${cancelMs} ms; backend ${before} -> ${after}`);
    await api.disconnect(probe.id);
  } catch (err) {
    results.error = err instanceof Error ? err.message : String(err);
    log(`error: ${results.error}`);
  }
  results.totalMs = Math.round(performance.now() - t0);
  await api.bench.Report(JSON.stringify(results));
}
