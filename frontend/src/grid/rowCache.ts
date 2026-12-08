import type { Row } from "../api";

export type FetchRows = (offset: number, limit: number) => Promise<Row[]>;

export interface CacheStats {
  /** Rows held in memory right now. */
  cachedRows: number;
  fetches: number;
  /** Round-trip time of each fetch, in ms. */
  fetchMs: number[];
}

/**
 * RowCache holds a bounded window of a result in blocks of rows, fetched from
 * Go on demand. The webview never holds more than maxBlocks * blockSize rows,
 * however large the result is.
 */
export class RowCache {
  private blocks = new Map<number, Row[]>(); // insertion order = LRU order
  private inflight = new Set<number>();
  private queue: number[] = [];
  private listeners = new Set<() => void>();
  private closed = false;
  readonly stats: CacheStats = { cachedRows: 0, fetches: 0, fetchMs: [] };

  constructor(
    private fetchRows: FetchRows,
    readonly blockSize = 200,
    private maxBlocks = 40,
    private maxInflight = 4,
  ) {}

  /** The row at index, or undefined while it is loading. */
  get(index: number): Row | undefined {
    const block = this.blocks.get(Math.floor(index / this.blockSize));
    return block?.[index % this.blockSize];
  }

  /**
   * Ask for rows [first, last). Blocks outside the newest request are dropped
   * from the queue, so a fast scroll does not fetch every block it passed.
   */
  request(first: number, last: number, rowCount: number) {
    if (this.closed) return;
    const want: number[] = [];
    const lastBlock = Math.floor((Math.min(last, rowCount) - 1) / this.blockSize);
    for (let b = Math.floor(first / this.blockSize); b <= lastBlock; b++) {
      const block = this.blocks.get(b);
      const expected = Math.min(this.blockSize, rowCount - b * this.blockSize);
      if (block && block.length >= expected) {
        // Mark as recently used.
        this.blocks.delete(b);
        this.blocks.set(b, block);
        continue;
      }
      if (!this.inflight.has(b)) want.push(b);
    }
    this.queue = want;
    this.pump();
  }

  onChange(l: () => void): () => void {
    this.listeners.add(l);
    return () => this.listeners.delete(l);
  }

  close() {
    this.closed = true;
    this.blocks.clear();
    this.queue = [];
    this.stats.cachedRows = 0;
  }

  private pump() {
    while (this.inflight.size < this.maxInflight && this.queue.length > 0) {
      const b = this.queue.shift()!;
      this.inflight.add(b);
      const start = performance.now();
      this.fetchRows(b * this.blockSize, this.blockSize)
        .then((rows) => {
          if (this.closed) return;
          this.stats.fetches++;
          this.stats.fetchMs.push(performance.now() - start);
          this.blocks.delete(b);
          this.blocks.set(b, rows);
          while (this.blocks.size > this.maxBlocks) {
            const oldest = this.blocks.keys().next().value!;
            this.blocks.delete(oldest);
          }
          this.stats.cachedRows = 0;
          for (const r of this.blocks.values()) this.stats.cachedRows += r.length;
          for (const l of this.listeners) l();
        })
        .catch((err) => console.error("fetch rows", err))
        .finally(() => {
          this.inflight.delete(b);
          this.pump();
        });
    }
  }
}
