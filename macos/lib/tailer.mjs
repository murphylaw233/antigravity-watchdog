import fs from 'node:fs';
import path from 'node:path';
import { classifyLine } from './classifier.mjs';

const MAX_CHUNK_BYTES = 512 * 1024;
const DISCOVER_INTERVAL_MS = 5000;

export class TranscriptTailer {
  constructor(geminiRoot, onEvent) {
    this.geminiRoot = geminiRoot;
    this.onEvent = onEvent;
    this.files = new Map(); // filePath -> { convId, offset }
    this.lastDiscoverAt = 0;
    this.bootInitialScanDone = false;
  }

  registerFile(convId, filePath, startFromEnd = false) {
    if (!filePath || this.files.has(filePath)) return;
    let offset = 0;
    try {
      if (startFromEnd && fs.existsSync(filePath)) {
        offset = fs.statSync(filePath).size;
      }
    } catch { offset = 0; }
    this.files.set(filePath, { convId, offset });
  }

  discoverActiveFiles(force = false) {
    const now = Date.now();
    if (!force && this.lastDiscoverAt > 0 && now - this.lastDiscoverAt < DISCOVER_INTERVAL_MS) {
      return;
    }
    this.lastDiscoverAt = now;

    // Prune deleted or stale (>24h idle) files from tracking map
    for (const filePath of this.files.keys()) {
      try {
        const st = fs.statSync(filePath);
        if (now - st.mtimeMs > 24 * 3600 * 1000) {
          this.files.delete(filePath);
        }
      } catch {
        this.files.delete(filePath);
      }
    }

    const startFromEnd = !this.bootInitialScanDone;
    this.bootInitialScanDone = true;

    const brainDir = path.join(this.geminiRoot, 'antigravity', 'brain');
    try {
      if (!fs.existsSync(brainDir)) return;
      for (const entry of fs.readdirSync(brainDir, { withFileTypes: true })) {
        if (!entry.isDirectory()) continue;
        const tPath = path.join(brainDir, entry.name, '.system_generated', 'logs', 'transcript.jsonl');
        if (this.files.has(tPath)) continue;
        try {
          const st = fs.statSync(tPath);
          // Only attach recently active transcripts (last 24h)
          if (now - st.mtimeMs <= 24 * 3600 * 1000) {
            this.registerFile(entry.name, tPath, startFromEnd);
          }
        } catch { /* ignore */ }
      }
    } catch { /* ignore */ }
  }

  poll() {
    this.discoverActiveFiles(false);
    for (const [filePath, meta] of this.files.entries()) {
      let st;
      try {
        st = fs.statSync(filePath);
      } catch {
        this.files.delete(filePath);
        continue;
      }
      if (st.size < meta.offset) {
        meta.offset = 0;
      }
      if (st.size === meta.offset) continue;

      const toRead = Math.min(st.size - meta.offset, MAX_CHUNK_BYTES);
      const buf = Buffer.allocUnsafe(toRead);
      let fd;
      try {
        fd = fs.openSync(filePath, 'r');
        const bytesRead = fs.readSync(fd, buf, 0, toRead, meta.offset);
        if (bytesRead <= 0) continue;

        const nlIdx = buf.lastIndexOf(0x0a, bytesRead - 1);
        if (nlIdx === -1) {
          // Skip oversized incomplete line (>512 KiB) so tailer never stalls
          if (bytesRead >= MAX_CHUNK_BYTES) {
            meta.offset += bytesRead;
          }
          continue;
        }

        meta.offset += nlIdx + 1;
        const text = buf.subarray(0, nlIdx).toString('utf8');
        for (const line of text.split('\n')) {
          const ev = classifyLine(meta.convId, line);
          if (ev) this.onEvent(ev);
        }
      } catch {
        // read-only, never crash daemon
      } finally {
        if (fd !== undefined) {
          try { fs.closeSync(fd); } catch { /* ignore */ }
        }
      }
    }
  }
}
