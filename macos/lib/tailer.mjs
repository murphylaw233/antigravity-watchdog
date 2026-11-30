import fs from 'node:fs';
import path from 'node:path';
import { classifyLine } from './classifier.mjs';

export class TranscriptTailer {
  constructor(geminiRoot, onEvent) {
    this.geminiRoot = geminiRoot;
    this.onEvent = onEvent;
    this.files = new Map(); // filePath -> { convId, offset, remainder }
  }

  registerFile(convId, filePath, startFromEnd = true) {
    if (!filePath || this.files.has(filePath)) return;
    let offset = 0;
    try {
      if (startFromEnd && fs.existsSync(filePath)) {
        offset = fs.statSync(filePath).size;
      }
    } catch { offset = 0; }
    this.files.set(filePath, { convId, offset, remainder: '' });
  }

  discoverActiveFiles() {
    const brainDir = path.join(this.geminiRoot, 'antigravity', 'brain');
    try {
      if (!fs.existsSync(brainDir)) return;
      const now = Date.now();
      for (const entry of fs.readdirSync(brainDir, { withFileTypes: true })) {
        if (!entry.isDirectory()) continue;
        const tPath = path.join(brainDir, entry.name, '.system_generated', 'logs', 'transcript.jsonl');
        if (this.files.has(tPath)) continue;
        try {
          const st = fs.statSync(tPath);
          // Only attach recently active transcripts (last 24h)
          if (now - st.mtimeMs <= 24 * 3600 * 1000) {
            this.registerFile(entry.name, tPath, true);
          }
        } catch { /* ignore */ }
      }
    } catch { /* ignore */ }
  }

  poll() {
    this.discoverActiveFiles();
    for (const [filePath, meta] of this.files.entries()) {
      let st;
      try {
        st = fs.statSync(filePath);
      } catch {
        continue;
      }
      if (st.size < meta.offset) {
        meta.offset = 0;
        meta.remainder = '';
      }
      if (st.size === meta.offset) continue;

      const toRead = Math.min(st.size - meta.offset, 512 * 1024);
      const buf = Buffer.allocUnsafe(toRead);
      let fd;
      try {
        fd = fs.openSync(filePath, 'r');
        const bytesRead = fs.readSync(fd, buf, 0, toRead, meta.offset);
        meta.offset += bytesRead;
        const text = meta.remainder + buf.subarray(0, bytesRead).toString('utf8');
        const lines = text.split('\n');
        meta.remainder = lines.pop() || '';
        for (const line of lines) {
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
