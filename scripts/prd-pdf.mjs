#!/usr/bin/env node
// Renders docs/prd/2026-12-18-prd-priority-ranking.md to a dependency-free PDF.
// The PDF is intentionally generated with base-14 fonts and vector diagrams so
// it can be rebuilt on any box with Node and no browser/LaTeX/PDF toolchain.
//
// Usage: node scripts/prd-pdf.mjs [input.md] [output.pdf]

import fs from 'node:fs';
import path from 'node:path';

const here = path.dirname(new URL(import.meta.url).pathname);
const root = path.resolve(here, '..');
const input = process.argv[2] || path.join(root, 'docs/prd/2026-12-18-prd-priority-ranking.md');
const output = process.argv[3] || path.join(root, 'docs/prd/2026-12-18-prd-priority-ranking.pdf');

const PAGE_W = 595.28;
const PAGE_H = 841.89;
const MARGIN_X = 46;
const MARGIN_TOP = 48;
const MARGIN_BOTTOM = 44;
const CONTENT_W = PAGE_W - 2 * MARGIN_X;

const FONT = { regular: 'F1', bold: 'F2', italic: 'F3', mono: 'F4' };
const FONT_NUM = { F1: 1, F2: 2, F3: 3, F4: 4 };
const FONT_FACTOR = { F1: 0.51, F2: 0.56, F3: 0.5, F4: 0.6 };

const PALETTE = {
  ink: [0.12, 0.13, 0.15],
  muted: [0.38, 0.4, 0.44],
  rule: [0.78, 0.8, 0.84],
  soft: [0.95, 0.96, 0.98],
  accent: [0.13, 0.36, 0.68],
  accent2: [0.74, 0.35, 0.12],
  gate: [0.55, 0.55, 0.58],
  white: [1, 1, 1],
};

function sanitize(s) {
  return String(s)
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/[\u2018\u2019]/g, "'")
    .replace(/[\u201c\u201d]/g, '"')
    .replace(/[\u2013\u2014]/g, '-')
    .replace(/\u2026/g, '...')
    .replace(/[\u2192\u21d2]/g, '->')
    .replace(/[\u2190\u21d0]/g, '<-')
    .replace(/[\u2264]/g, '<=')
    .replace(/[\u2265]/g, '>=')
    .replace(/[\u2248]/g, '~')
    .replace(/[\u00d7]/g, 'x')
    .replace(/[\u00b7]/g, '-')
    .replace(/[\u00b1]/g, '+/-')
    .replace(/[\u00a7]/g, 'Sec. ')
    .replace(/[\u2605]/g, '*')
    .replace(/[\u2705\u2713]/g, '[x]')
    .replace(/[\u274c\u2717]/g, '[ ]')
    .replace(/[\u00a0]/g, ' ')
    .replace(/[^\x20-\x7e\n]/g, '')
    .replace(/\s+/g, ' ')
    .trim();
}

function pdfString(s) {
  return sanitize(s).replace(/\\/g, '\\\\').replace(/\(/g, '\\(').replace(/\)/g, '\\)');
}

function cleanInline(s) {
  return sanitize(
    String(s)
      .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
      .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
      .replace(/\*\*([^*]+)\*\*/g, '$1')
      .replace(/__([^_]+)__/g, '$1')
      .replace(/\*([^*]+)\*/g, '$1')
      .replace(/`([^`]+)`/g, '$1')
      .replace(/<[^>]+>/g, '')
  );
}

function textWidth(text, font, size) {
  const clean = sanitize(text);
  return clean.length * size * (FONT_FACTOR[font] || 0.51);
}

function wrapText(text, maxWidth, font, size) {
  const words = sanitize(text).split(' ').filter(Boolean);
  const lines = [];
  let line = '';
  for (let word of words) {
    // Break pathological long tokens (URLs, code) so they cannot overflow.
    if (textWidth(word, font, size) > maxWidth) {
      if (line) {
        lines.push(line);
        line = '';
      }
      let chunk = '';
      for (const ch of word) {
        if (textWidth(chunk + ch, font, size) > maxWidth && chunk) {
          lines.push(chunk);
          chunk = ch;
        } else {
          chunk += ch;
        }
      }
      line = chunk;
      continue;
    }
    const candidate = line ? `${line} ${word}` : word;
    if (textWidth(candidate, font, size) <= maxWidth || !line) {
      line = candidate;
    } else {
      lines.push(line);
      line = word;
    }
  }
  if (line) lines.push(line);
  return lines.length ? lines : [''];
}

function rgb(color) {
  return `${color[0]} ${color[1]} ${color[2]}`;
}

class Doc {
  constructor() {
    this.pages = [];
    this.page = 0;
    this.y = MARGIN_TOP;
    this.newPage();
  }

  newPage() {
    this.pages.push([]);
    this.page = this.pages.length;
    this.y = MARGIN_TOP;
    return this;
  }

  ops(s) {
    this.pages[this.page - 1].push(s);
  }

  ensure(height) {
    if (this.y + height > PAGE_H - MARGIN_BOTTOM - 14) this.newPage();
  }

  spacer(h) {
    this.y += h;
  }

  rule(color = PALETTE.rule, width = 0.6, indent = 0) {
    this.ensure(12);
    this.ops(`q ${rgb(color)} RG ${width} w ${MARGIN_X + indent} ${PAGE_H - this.y} m ${PAGE_W - MARGIN_X} ${PAGE_H - this.y} l S Q`);
    this.y += 8;
  }

  textLine(text, { font = FONT.regular, size = 10, color = PALETTE.ink, x = MARGIN_X, leading = 13 } = {}) {
    this.ops(
      `BT /${font} ${size} Tf ${rgb(color)} rg 1 0 0 1 ${x} ${PAGE_H - (this.y + size * 0.82)} Tm (${pdfString(text)}) Tj ET`
    );
    this.y += leading;
  }

  paragraph(text, { font = FONT.regular, size = 10, color = PALETTE.ink, leading = 14, indent = 0, maxWidth = CONTENT_W } = {}) {
    const lines = wrapText(cleanInline(text), maxWidth, font, size);
    for (const line of lines) {
      this.ensure(leading);
      this.textLine(line, { font, size, color, x: MARGIN_X + indent, leading });
    }
  }

  heading(text, level) {
    const clean = cleanInline(text);
    const conf = level === 2
      ? { size: 17, leading: 21, before: 12, after: 8, rule: true }
      : level === 3
        ? { size: 12.5, leading: 16, before: 9, after: 4, rule: false }
        : { size: 10.8, leading: 14, before: 6, after: 2, rule: false };
    const wrapped = wrapText(clean, CONTENT_W, FONT.bold, conf.size);
    this.ensure(conf.before + wrapped.length * conf.leading + conf.after + (conf.rule ? 8 : 0));
    this.y += conf.before;
    for (const line of wrapped) {
      this.textLine(line, { font: FONT.bold, size: conf.size, color: PALETTE.ink, leading: conf.leading });
    }
    if (conf.rule) {
      this.ops(`q ${rgb(PALETTE.accent)} RG 1.2 w ${MARGIN_X} ${PAGE_H - (this.y + 1)} m ${MARGIN_X + 46} ${PAGE_H - (this.y + 1)} l S Q`);
      this.y += 7;
    }
    this.y += conf.after;
  }

  bullet(text, level = 0, orderedLabel = '') {
    const indent = 14 + level * 16;
    const marker = orderedLabel ? `${orderedLabel} ` : (level ? '-' : '-');
    const size = 9.8;
    const leading = 13.4;
    const lines = wrapText(cleanInline(text), CONTENT_W - indent - 12, FONT.regular, size);
    for (let i = 0; i < lines.length; i++) {
      this.ensure(leading);
      if (i === 0) {
        this.textLine(marker, { font: FONT.bold, size, color: PALETTE.accent, x: MARGIN_X + indent - 10, leading });
      }
      this.textLine(lines[i], { font: FONT.regular, size, color: PALETTE.ink, x: MARGIN_X + indent, leading });
    }
    this.y += 1.5;
  }

  code(lines) {
    const size = 8;
    const leading = 10.5;
    const padding = 7;
    const wrapped = [];
    for (const raw of lines) {
      const pieces = wrapText(raw || ' ', CONTENT_W - padding * 2, FONT.mono, size);
      wrapped.push(...pieces);
    }
    const boxH = wrapped.length * leading + padding * 2;
    this.ensure(boxH + 6);
    const top = this.y;
    this.ops(`q ${rgb(PALETTE.soft)} rg ${MARGIN_X} ${PAGE_H - top - boxH} ${CONTENT_W} ${boxH} re f Q`);
    this.y += padding;
    for (const line of wrapped) {
      this.textLine(line, { font: FONT.mono, size, color: [0.2, 0.24, 0.3], x: MARGIN_X + padding, leading });
    }
    this.y += padding + 4;
  }

  table(rows) {
    if (!rows.length) return;
    const cols = Math.max(...rows.map(r => r.length));
    const padded = rows.map(r => Array.from({ length: cols }, (_, i) => cleanInline(r[i] || '')));
    const header = padded[0];
    const body = padded.slice(1);
    const weights = detectWeights(header);
    const totalWeight = weights.reduce((a, b) => a + b, 0);
    const widths = weights.map(w => (CONTENT_W * w) / totalWeight);
    const size = 7.2;
    const leading = 9.1;
    const padX = 4;
    const padY = 4;

    const layoutRow = (cells, bold) => {
      const wrapped = cells.map((cell, i) => wrapText(cell, widths[i] - padX * 2, bold ? FONT.bold : FONT.regular, size));
      const lines = Math.max(...wrapped.map(w => w.length));
      return { wrapped, height: lines * leading + padY * 2 };
    };

    const headerLayout = layoutRow(header, true);
    const drawHeader = () => {
      this.ensure(headerLayout.height + 4);
      const top = this.y;
      this.ops(`q ${rgb(PALETTE.soft)} rg ${MARGIN_X} ${PAGE_H - top - headerLayout.height} ${CONTENT_W} ${headerLayout.height} re f Q`);
      let x = MARGIN_X;
      for (let i = 0; i < cols; i++) {
        this.y = top + padY;
        for (const line of headerLayout.wrapped[i]) {
          this.textLine(line, { font: FONT.bold, size, color: PALETTE.ink, x: x + padX, leading });
        }
        x += widths[i];
      }
      this.ops(`q ${rgb(PALETTE.rule)} RG 0.5 w ${MARGIN_X} ${PAGE_H - (top + headerLayout.height)} m ${MARGIN_X + CONTENT_W} ${PAGE_H - (top + headerLayout.height)} l S Q`);
      this.y = top + headerLayout.height;
    };

    drawHeader();
    for (const row of body) {
      const layout = layoutRow(row, false);
      if (this.y + layout.height > PAGE_H - MARGIN_BOTTOM - 14) {
        this.newPage();
        drawHeader();
      }
      const top = this.y;
      let x = MARGIN_X;
      for (let i = 0; i < cols; i++) {
        this.y = top + padY;
        for (const line of layout.wrapped[i]) {
          this.textLine(line, { font: FONT.regular, size, color: PALETTE.ink, x: x + padX, leading });
        }
        x += widths[i];
      }
      this.y = top + layout.height;
      this.ops(`q ${rgb(PALETTE.rule)} RG 0.35 w ${MARGIN_X} ${PAGE_H - this.y} m ${MARGIN_X + CONTENT_W} ${PAGE_H - this.y} l S Q`);
    }
    this.y += 7;
  }
}

function detectWeights(header) {
  const h = header.map(x => x.toLowerCase());
  if (h.some(x => x.includes('rank')) && h.some(x => x.includes('prd'))) return [0.06, 0.17, 0.15, 0.38, 0.24];
  if (h.some(x => x.includes('trigger')) && h.some(x => x.includes('status'))) return [0.22, 0.14, 0.40, 0.24];
  if (h.some(x => x.includes('anchor'))) return [0.30, 0.70];
  if (h.length === 2) return [0.42, 0.58];
  if (h.length === 3) return [0.25, 0.25, 0.50];
  return Array.from({ length: h.length }, () => 1);
}

function arrowPath(doc, points, { color = PALETTE.accent, dashed = false } = {}) {
  if (points.length < 2) return;
  const pdfPoints = points.map(([x, y]) => [x, PAGE_H - y]);
  const dash = dashed ? '[4 3] 0 d' : '[] 0 d';
  const path = pdfPoints.map(([x, y], i) => `${i === 0 ? 'm' : 'l'} ${x} ${y}`).join(' ');
  doc.ops(`q ${rgb(color)} RG 1.1 w ${dash} ${path} S Q`);
  const [x1, top1] = pdfPoints[pdfPoints.length - 2];
  const [x2, top2] = pdfPoints[pdfPoints.length - 1];
  const ang = Math.atan2(top2 - top1, x2 - x1);
  const a = 5;
  const p1 = [x2 - a * Math.cos(ang - 0.45), top2 - a * Math.sin(ang - 0.45)];
  const p2 = [x2 - a * Math.cos(ang + 0.45), top2 - a * Math.sin(ang + 0.45)];
  doc.ops(`q ${rgb(color)} rg ${x2} ${top2} m ${p1[0]} ${p1[1]} l ${p2[0]} ${p2[1]} l f Q`);
}

function box(doc, x, top, w, h, title, sub, { fill = [0.97, 0.98, 1], stroke = PALETTE.accent, dashed = false } = {}) {
  const dash = dashed ? '[4 3] 0 d' : '[] 0 d';
  doc.ops(`q ${rgb(fill)} rg ${rgb(stroke)} RG 1 w ${dash} ${x} ${PAGE_H - top - h} ${w} ${h} re B Q`);
  doc.y = top + 11;
  const titleLines = wrapText(title, w - 12, FONT.bold, 8.3);
  for (const line of titleLines) {
    doc.textLine(line, { font: FONT.bold, size: 8.3, color: PALETTE.ink, x: x + 6, leading: 10 });
  }
  if (sub) {
    const subLines = wrapText(sub, w - 12, FONT.regular, 6.8);
    for (const line of subLines.slice(0, 3)) {
      doc.textLine(line, { font: FONT.regular, size: 6.8, color: PALETTE.muted, x: x + 6, leading: 8.2 });
    }
  }
}

function parseFlowchart(lines) {
  const nodes = new Map();
  const edges = [];
  const nodeRe = /([A-Za-z][A-Za-z0-9_]*)\["([^"]*)"\](\s*:::(\w+))?/g;
  for (const raw of lines) {
    const line = raw.trim();
    if (!line || /^(flowchart|classDef|%%)\b/.test(line)) continue;
    let m;
    while ((m = nodeRe.exec(line))) {
      nodes.set(m[1], { id: m[1], label: m[2], gated: m[4] === 'gated' });
    }
    if (!line.includes('-->') && !line.includes('.->')) continue;
    if (line.includes('-.') && line.includes('.->')) {
      const dashedRe = /^\s*([A-Za-z][A-Za-z0-9_]*)(?:\["[^"]*"\])?(?:\s*:::\w+)?\s*-\.\s*(?:"([^"]*)"|([^.]*?))?\s*\.->\s*([A-Za-z][A-Za-z0-9_]*)/;
      const dm = line.match(dashedRe);
      if (dm) {
        const label = dm[2] || (dm[3] || '').trim();
        edges.push({ from: dm[1], to: dm[4], dashed: true, label });
      }
    } else {
      const [left, right] = line.split('-->');
      const from = (left.match(/^\s*([A-Za-z][A-Za-z0-9_]*)/) || [])[1];
      const to = (right && right.match(/^\s*([A-Za-z][A-Za-z0-9_]*)/) || [])[1];
      if (from && to) edges.push({ from, to, dashed: false });
    }
  }
  return { nodes, edges };
}

function renderDependencyDiagram(doc, lines) {
  const { nodes, edges } = parseFlowchart(lines);
  const boxW = 92;
  const gap = 18;
  const xs = [MARGIN_X + 20, MARGIN_X + 20 + (boxW + gap), MARGIN_X + 20 + 2 * (boxW + gap), MARGIN_X + 20 + 3 * (boxW + gap)];
  const grid = {
    F0: [0, 0], F5: [1, 0], F1: [2, 0], ST: [3, 0],
    F2: [0, 1], F3: [1, 1], F4: [3, 1],
    F6: [1, 2], F7: [2, 2], F3P: [0, 2],
  };
  const subtitles = {
    F0: 'evidence + cost ledger', F5: 'users + ownership', F1: 'stranger -> first PR',
    ST: 'unattended microVMs', F4: 'viewer-first + apps', F3: 'per-pair cap 12',
    F2: 'subscription + compute meter', F3P: 'signup + retention',
    F6: 'gated: T2 -> ADR -> S-5a', F7: 'gated: T3 license + API',
  };
  const titleSize = 8.3;
  const titleLeading = 10;
  const subSize = 6.8;
  const subLeading = 8.2;
  const padTop = 11;
  const padBottom = 8;

  // Size every box from its wrapped title and subtitle instead of assuming a
  // fixed height; the ADR-qualified labels can wrap to three title lines.
  const metrics = new Map();
  for (const node of nodes.values()) {
    if (!grid[node.id]) continue;
    const titleLines = wrapText(node.label, boxW - 12, FONT.bold, titleSize);
    const subLines = subtitles[node.id]
      ? wrapText(subtitles[node.id], boxW - 12, FONT.regular, subSize).slice(0, 3)
      : [];
    metrics.set(node.id, {
      titleLines,
      subLines,
      h: padTop + titleLines.length * titleLeading + subLines.length * subLeading + padBottom,
    });
  }

  const rowHeights = [0, 0, 0];
  for (const [id, [, row]] of Object.entries(grid)) {
    if (metrics.has(id)) rowHeights[row] = Math.max(rowHeights[row], metrics.get(id).h);
  }
  const rowGap = 24;
  const rowOffsets = [20, 0, 0];
  rowOffsets[1] = rowOffsets[0] + rowHeights[0] + rowGap;
  rowOffsets[2] = rowOffsets[1] + rowHeights[1] + rowGap;
  const diagramH = rowOffsets[2] + rowHeights[2] + 18;

  doc.ensure(diagramH);
  const base = doc.y;
  const layout = {};
  for (const [id, [col, row]] of Object.entries(grid)) {
    if (!metrics.has(id)) continue;
    layout[id] = { x: xs[col], y: base + rowOffsets[row], h: metrics.get(id).h, col, row, id };
  }

  for (const node of nodes.values()) {
    const pos = layout[node.id];
    if (!pos) continue;
    box(doc, pos.x, pos.y, boxW, pos.h, node.label, subtitles[node.id],
      node.gated ? { fill: [0.97, 0.97, 0.97], stroke: PALETTE.gate, dashed: true } : {});
  }

  for (const edge of edges) {
    const a = layout[edge.from];
    const b = layout[edge.to];
    if (!a || !b) continue;
    let points;
    if (a.row === b.row) {
      const rightward = b.x > a.x;
      const x1 = rightward ? a.x + boxW : a.x;
      const x2 = rightward ? b.x : b.x + boxW;
      const y = a.y + a.h / 2;
      points = [[x1, y], [x2, y]];
    } else if (a.col === b.col) {
      const downward = b.y > a.y;
      const x = a.x + boxW / 2;
      const y1 = downward ? a.y + a.h : a.y;
      const y2 = downward ? b.y : b.y + b.h;
      // Route around any node that sits between the two ends of a vertical
      // edge. In particular F-6 -> F-5 must not cut through F-3's box.
      const lo = Math.min(a.y, b.y);
      const hi = Math.max(a.y + a.h, b.y + b.h);
      const obstacles = Object.values(layout).filter(o =>
        o !== a && o !== b && o.col === a.col && o.y > lo && o.y + o.h < hi
      );
      if (obstacles.length) {
        const minTop = Math.min(...obstacles.map(o => o.y));
        const maxBottom = Math.max(...obstacles.map(o => o.y + o.h));
        const sideX = a.x - 8 >= MARGIN_X + 2 ? a.x - 8 : a.x + boxW + 8;
        if (downward) {
          points = [[x, y1], [x, minTop - 8], [sideX, minTop - 8], [sideX, maxBottom + 8], [x, maxBottom + 8], [x, y2]];
        } else {
          points = [[x, y1], [x, maxBottom + 8], [sideX, maxBottom + 8], [sideX, minTop - 8], [x, minTop - 8], [x, y2]];
        }
      } else {
        points = [[x, y1], [x, y2]];
      }
    } else {
      const downward = b.y > a.y;
      const x1 = a.x + boxW / 2;
      const y1 = downward ? a.y + a.h : a.y;
      const x2 = b.x + boxW / 2;
      const y2 = downward ? b.y : b.y + b.h;
      points = [[x1, y1], [x2, y2]];
    }
    const gated = edge.dashed || nodes.get(edge.from)?.gated || nodes.get(edge.to)?.gated;
    const stroke = gated ? PALETTE.gate : PALETTE.accent;
    arrowPath(doc, points, gated ? { color: stroke, dashed: true } : {});
    if (edge.label) {
      const labelSize = 6.2;
      const label = sanitize(edge.label);
      const tw = textWidth(label, FONT.regular, labelSize);
      const nodes = Object.values(layout);
      // Try each path segment and pick one whose label background does not
      // overlap any node box; fall back to the least-overlapping segment.
      let best = null;
      for (let i = 0; i < points.length - 1; i++) {
        const [ax, ay] = points[i];
        const [bx, by] = points[i + 1];
        const lx = (ax + bx) / 2;
        const ly = (ay + by) / 2 - 4;
        const tx = Math.max(MARGIN_X, Math.min(PAGE_W - MARGIN_X - tw, lx - tw / 2));
        const rx1 = tx - 2;
        const ry1 = ly - 1.5;
        const rx2 = tx + tw + 2;
        const ry2 = ly + 7;
        const overlaps = nodes.filter(n =>
          rx1 < n.x + boxW && rx2 > n.x && ry1 < n.y + n.h && ry2 > n.y
        ).length;
        if (!best || overlaps < best.overlaps) {
          best = { tx, ly, overlaps };
          if (overlaps === 0) break;
        }
      }
      const { tx, ly } = best;
      doc.ops(`q ${rgb(PALETTE.white)} rg ${tx - 2} ${PAGE_H - (ly + 7)} ${tw + 4} 8.5 re f Q`);
      doc.ops(`BT /${FONT.regular} ${labelSize} Tf ${rgb(PALETTE.muted)} rg 1 0 0 1 ${tx} ${PAGE_H - (ly + 5)} Tm (${pdfString(label)}) Tj ET`);
    }
  }

  doc.y = base + diagramH;
}

function parseGanttLines(lines) {
  const tasks = [];
  const byId = new Map();
  let section = '';
  const iso = s => {
    const m = s.match(/^(\d{4})-(\d{2})-(\d{2})$/);
    return m ? Date.UTC(Number(m[1]), Number(m[2]) - 1, Number(m[3])) : null;
  };
  for (const raw of lines) {
    const line = raw.trim();
    if (!line || /^(gantt|title|dateFormat|axisFormat)\b/.test(line)) continue;
    const sec = line.match(/^section\s+(.+)$/i);
    if (sec) {
      section = sec[1].trim();
      continue;
    }
    const m = line.match(/^(.+?)\s*:\s*([A-Za-z0-9_-]+)\s*,\s*(.+?)\s*,\s*(.+?)\s*$/);
    if (!m) continue;
    const startRaw = m[3].trim();
    let start = null;
    if (startRaw.startsWith('after ')) {
      const prev = byId.get(startRaw.slice(6).trim());
      if (prev) start = prev.end;
    } else {
      start = iso(startRaw);
    }
    if (!start) continue;
    const dur = m[4].trim().match(/^(\d+)d$/);
    if (!dur) continue;
    const end = start + Number(dur[1]) * 86400000;
    const task = { id: m[2], label: m[1].trim(), section, start, end };
    tasks.push(task);
    byId.set(task.id, task);
  }
  return tasks;
}

function renderRoadmapDiagram(doc, lines) {
  const tasks = parseGanttLines(lines);
  const rowHeight = 19;
  const barHeight = 8;
  const axisOffset = 28;
  const firstRowOffset = 18;
  const lastRowBottom = axisOffset + firstRowOffset + Math.max(0, tasks.length - 1) * rowHeight + barHeight;
  const diagramH = lastRowBottom + 14;
  doc.ensure(diagramH);
  const top = doc.y;
  const left = MARGIN_X + 72;
  const right = PAGE_W - MARGIN_X - 8;
  const chartW = right - left;
  const start = Date.UTC(2026, 11, 15);
  const end = Date.UTC(2027, 2, 31);
  const xFor = d => left + ((d - start) / (end - start)) * chartW;
  const date = s => Date.UTC(...s.split('-').map((v, i) => i === 1 ? Number(v) - 1 : Number(v)));

  const axisY = top + axisOffset;
  doc.ops(`q ${rgb(PALETTE.rule)} RG 0.6 w ${left} ${PAGE_H - axisY} m ${right} ${PAGE_H - axisY} l S Q`);
  const months = [
    ['Dec 2026', '2026-12-01'], ['Jan 2027', '2027-01-01'], ['Feb 2027', '2027-02-01'], ['Mar 2027', '2027-03-01'],
  ];
  for (const [label, isoDate] of months) {
    const x = xFor(date(isoDate));
    doc.ops(`q ${rgb(PALETTE.rule)} RG 0.4 w ${x} ${PAGE_H - axisY} m ${x} ${PAGE_H - (top + lastRowBottom)} l S Q`);
    doc.y = axisY + 5;
    doc.textLine(label, { font: FONT.regular, size: 6.8, color: PALETTE.muted, x: Math.min(x + 2, right - 38), leading: 8 });
  }

  tasks.forEach((task, i) => {
    const gated = task.section.toLowerCase().includes('trigger');
    const color = gated ? PALETTE.gate : (task.section.toLowerCase().includes('product depth') ? PALETTE.accent2 : PALETTE.accent);
    const label = task.label.replace(/\s+PRD$/, '');
    const y = axisY + firstRowOffset + i * rowHeight;
    doc.y = y - 4;
    doc.textLine(label, { font: FONT.regular, size: 7, color: gated ? PALETTE.gate : PALETTE.ink, x: MARGIN_X, leading: 9 });
    const x1 = xFor(task.start);
    const x2 = xFor(task.end);
    const dashed = gated ? '[3 3] 0 d' : '[] 0 d';
    doc.ops(`q ${rgb(color)} rg ${dashed} ${x1} ${PAGE_H - (y + 9)} ${Math.max(4, x2 - x1)} ${barHeight} re f Q`);
  });
  doc.y = top + diagramH;
}

function renderCover(doc) {
  doc.y = 80;
  doc.ops(`q ${rgb(PALETTE.accent)} rg ${MARGIN_X} ${PAGE_H - 88} 8 8 re f Q`);
  doc.y = 100;
  doc.textLine('PRODUCT REQUIREMENTS', { font: FONT.bold, size: 9, color: PALETTE.accent, leading: 12 });
  doc.y = 112;
  doc.textLine('PRD Priority Ranking', { font: FONT.bold, size: 30, color: PALETTE.ink, leading: 36 });
  doc.y = 150;
  doc.textLine('Web-app-first product', { font: FONT.regular, size: 16, color: PALETTE.muted, leading: 21 });
  doc.y = 184;
  doc.textLine('2026-12-18  |  Decision  |  repo owner', { font: FONT.regular, size: 9.5, color: PALETTE.muted, leading: 13 });

  doc.y = 208;
  doc.para && doc.para;
  doc.paragraph(
    'What to PRD first: F0 invite pilot, F-5 membership, F1 onboarding, ST scheduled tasks, F-4 artifacts, F-3 loop guard. ADR-0009 then continues with F2 metering and F3 public launch. F-6 permissions and F-7 memory stay trigger-gated.',
    { size: 10.5, leading: 15, maxWidth: CONTENT_W - 20 }
  );

  // Ranked ladder on the cover.
  const top = 270;
  const items = [
    ['1', 'F0 invite pilot (ADR-0009)', 'evidence + real cost/task'],
    ['2', 'F-5 membership (ADR-0012)', 'users, ownership, identity'],
    ['3', 'F1 onboarding (ADR-0009)', 'stranger -> first PR'],
    ['4', 'ST scheduled tasks (ADR-0009)', 'unattended microVM runs'],
    ['5', 'F-4 artifacts (ADR-0012)', 'viewer-first + data-backed apps'],
    ['6', 'F-3 loop guard (ADR-0012)', 'per-pair consecutive cap'],
    ['7', 'F2 metering (ADR-0009)', 'subscription + compute meter'],
    ['8', 'F3 public launch (ADR-0009)', 'signup + retention'],
  ];
  items.forEach(([n, title, sub], i) => {
    const y = top + i * 42;
    doc.ops(`q ${rgb(i < 4 ? [0.93, 0.96, 1] : [0.98, 0.96, 0.92])} rg ${MARGIN_X} ${PAGE_H - y - 32} ${CONTENT_W} 32 re f Q`);
    doc.ops(`q ${rgb(PALETTE.accent)} rg ${MARGIN_X} ${PAGE_H - y - 32} 5 32 re f Q`);
    doc.y = y + 8;
    doc.textLine(n, { font: FONT.bold, size: 14, color: PALETTE.accent, x: MARGIN_X + 14, leading: 16 });
    doc.textLine(title, { font: FONT.bold, size: 10.5, color: PALETTE.ink, x: MARGIN_X + 38, leading: 13 });
    doc.y = y + 22;
    doc.textLine(sub, { font: FONT.regular, size: 8, color: PALETTE.muted, x: MARGIN_X + 38, leading: 10 });
  });

  doc.y = top + items.length * 42 + 16;
  doc.paragraph(
    'Gated, not ranked: F-6 permissions/vault waits for T2 -> grant-schema ADR -> S-5a; F-7 memory waits for T3 (Siesta license + stable standalone API).',
    { size: 8.6, leading: 11.5, color: PALETTE.gate }
  );

  doc.y = PAGE_H - 92;
  doc.ops(`q ${rgb(PALETTE.rule)} RG 0.5 w ${MARGIN_X} ${PAGE_H - doc.y} m ${PAGE_W - MARGIN_X} ${PAGE_H - doc.y} l S Q`);
  doc.y += 8;
  doc.textLine('Companion source: docs/prd/2026-12-18-prd-priority-ranking.md', { font: FONT.regular, size: 7.5, color: PALETTE.muted, leading: 9 });
  doc.textLine('Sources: ADR-0009 Rev 6, ADR-0012 trigger check, ADR-0011 RT-01.', { font: FONT.regular, size: 7.5, color: PALETTE.muted, leading: 9 });
}

function parseMarkdownBody(markdown) {
  const lines = markdown.replace(/\r\n/g, '\n').split('\n');
  const firstH2 = lines.findIndex(l => /^##\s+/.test(l));
  const body = firstH2 >= 0 ? lines.slice(firstH2) : lines;
  const blocks = [];
  let i = 0;
  while (i < body.length) {
    const line = body[i];
    if (/^\s*$/.test(line)) {
      i++;
      continue;
    }
    const fence = line.match(/^```(\w*)/);
    if (fence) {
      const lang = fence[1] || '';
      const code = [];
      i++;
      while (i < body.length && !/^```/.test(body[i])) code.push(body[i++]);
      i++;
      blocks.push({ type: 'fence', lang, lines: code });
      continue;
    }
    if (/^###\s+/.test(line)) {
      blocks.push({ type: 'heading', level: 3, text: line.replace(/^###\s+/, '') });
      i++;
      continue;
    }
    if (/^##\s+/.test(line)) {
      blocks.push({ type: 'heading', level: 2, text: line.replace(/^##\s+/, '') });
      i++;
      continue;
    }
    if (/^#\s+/.test(line)) {
      blocks.push({ type: 'heading', level: 2, text: line.replace(/^#\s+/, '') });
      i++;
      continue;
    }
    if (/^\|/.test(line)) {
      const rows = [];
      while (i < body.length && /^\|/.test(body[i])) {
        const raw = body[i].trim().replace(/^\|/, '').replace(/\|$/, '');
        const cells = raw.split('|').map(c => c.trim());
        const isSep = cells.every(c => /^:?-{2,}:?$/.test(c));
        if (!isSep) rows.push(cells);
        i++;
      }
      blocks.push({ type: 'table', rows });
      continue;
    }
    if (/^\s*[-*]\s+/.test(line)) {
      const match = line.match(/^(\s*)[-*]\s+(.*)$/);
      const level = Math.min(2, Math.floor(match[1].length / 2));
      let text = match[2];
      i++;
      while (i < body.length && /^\s{2,}\S/.test(body[i]) && !/^\s*[-*]\s+/.test(body[i]) && !/^\s*\d+\.\s+/.test(body[i]) && !/^\|/.test(body[i])) {
        text += ' ' + body[i].trim();
        i++;
      }
      blocks.push({ type: 'bullet', level, text });
      continue;
    }
    const ordered = line.match(/^\s*(\d+)\.\s+(.*)$/);
    if (ordered) {
      let text = ordered[2];
      i++;
      while (i < body.length && /^\s{2,}\S/.test(body[i]) && !/^\s*[-*]\s+/.test(body[i]) && !/^\s*\d+\.\s+/.test(body[i]) && !/^\|/.test(body[i])) {
        text += ' ' + body[i].trim();
        i++;
      }
      blocks.push({ type: 'bullet', level: 0, orderedLabel: `${ordered[1]}.`, text });
      continue;
    }
    if (/^---+$/.test(line.trim())) {
      blocks.push({ type: 'rule' });
      i++;
      continue;
    }
    if (/^>\s+/.test(line.trim())) {
      blocks.push({ type: 'paragraph', text: line.replace(/^>\s+/, ''), quote: true });
      i++;
      continue;
    }
    let text = line.trim();
    i++;
    while (i < body.length && !/^\s*$/.test(body[i]) && !/^#/.test(body[i]) && !/^```/.test(body[i]) && !/^\|/.test(body[i]) && !/^\s*[-*]\s+/.test(body[i]) && !/^\s*\d+\.\s+/.test(body[i]) && !/^---+$/.test(body[i].trim()) && !/^>\s+/.test(body[i].trim())) {
      text += ' ' + body[i].trim();
      i++;
    }
    blocks.push({ type: 'paragraph', text });
  }
  return blocks;
}

function renderDoc(doc, blocks) {
  let firstH2 = true;
  for (const block of blocks) {
    if (block.type === 'heading' && block.level === 2) {
      if (!firstH2) doc.newPage();
      firstH2 = false;
      doc.heading(block.text, 2);
      continue;
    }
    if (block.type === 'heading') {
      doc.heading(block.text, block.level);
    } else if (block.type === 'paragraph') {
      doc.paragraph(block.text, { color: block.quote ? PALETTE.muted : PALETTE.ink, size: block.quote ? 9.3 : 9.8 });
    } else if (block.type === 'bullet') {
      doc.bullet(block.text, block.level, block.orderedLabel);
    } else if (block.type === 'rule') {
      doc.spacer(2);
      doc.rule();
    } else if (block.type === 'table') {
      doc.table(block.rows);
    } else if (block.type === 'fence') {
      if (block.lang === 'mermaid' && block.lines.join('\n').includes('flowchart')) {
        doc.heading('Dependency and gate diagram', 3);
        renderDependencyDiagram(doc, block.lines);
      } else if (block.lang === 'mermaid' && block.lines.join('\n').includes('gantt')) {
        doc.heading('Specification sequence', 3);
        renderRoadmapDiagram(doc, block.lines);
      } else {
        doc.code(block.lines);
      }
    }
  }
}

function serialize(doc) {
  const objects = [];
  const add = (body) => {
    objects.push(body);
    return objects.length;
  };

  add('<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>'); // 1
  add('<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>'); // 2
  add('<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Oblique /Encoding /WinAnsiEncoding >>'); // 3
  add('<< /Type /Font /Subtype /Type1 /BaseFont /Courier /Encoding /WinAnsiEncoding >>'); // 4
  const pagesObj = add(''); // 5 placeholder

  const pageRefs = [];
  doc.pages.forEach((ops, index) => {
    const footer = [
      `q ${rgb(PALETTE.rule)} RG 0.35 w ${MARGIN_X} ${PAGE_H - (PAGE_H - MARGIN_BOTTOM + 10)} m ${PAGE_W - MARGIN_X} ${PAGE_H - (PAGE_H - MARGIN_BOTTOM + 10)} l S Q`,
      `BT /F1 7 Tf ${rgb(PALETTE.muted)} rg 1 0 0 1 ${MARGIN_X} ${PAGE_H - (PAGE_H - MARGIN_BOTTOM + 20)} Tm (${pdfString('PRD Priority Ranking - 2026-12-18')}) Tj ET`,
      `BT /F1 7 Tf ${rgb(PALETTE.muted)} rg 1 0 0 1 ${PAGE_W - MARGIN_X - 44} ${PAGE_H - (PAGE_H - MARGIN_BOTTOM + 20)} Tm (${pdfString(`Page ${index + 1} / ${doc.pages.length}`)}) Tj ET`,
    ].join('\n');
    const stream = `${ops.join('\n')}\n${footer}\n`;
    const contentObj = add(`<< /Length ${Buffer.byteLength(stream, 'latin1')} >>\nstream\n${stream}endstream`);
    const pageObj = add(
      `<< /Type /Page /Parent ${pagesObj} 0 R /MediaBox [0 0 ${PAGE_W} ${PAGE_H}] ` +
      `/Resources << /Font << /F1 1 0 R /F2 2 0 R /F3 3 0 R /F4 4 0 R >> >> /Contents ${contentObj} 0 R >>`
    );
    pageRefs.push(pageObj);
  });

  objects[pagesObj - 1] = `<< /Type /Pages /Kids [${pageRefs.map(n => `${n} 0 R`).join(' ')}] /Count ${pageRefs.length} >>`;
  const catalogObj = add(`<< /Type /Catalog /Pages ${pagesObj} 0 R >>`);

  let out = '%PDF-1.4\n%\xe2\xe3\xcf\xd3\n';
  const offsets = [0];
  objects.forEach((body, index) => {
    offsets.push(Buffer.byteLength(out, 'latin1'));
    out += `${index + 1} 0 obj\n${body}\nendobj\n`;
  });
  const xrefOffset = Buffer.byteLength(out, 'latin1');
  out += `xref\n0 ${objects.length + 1}\n0000000000 65535 f \n`;
  for (let i = 1; i <= objects.length; i++) {
    out += `${String(offsets[i]).padStart(10, '0')} 00000 n \n`;
  }
  out += `trailer\n<< /Size ${objects.length + 1} /Root ${catalogObj} 0 R >>\nstartxref\n${xrefOffset}\n%%EOF\n`;
  return Buffer.from(out, 'latin1');
}

const markdown = fs.readFileSync(input, 'utf8');
const doc = new Doc();
renderCover(doc);
doc.newPage();
renderDoc(doc, parseMarkdownBody(markdown));
const pdf = serialize(doc);
fs.writeFileSync(output, pdf);
console.log(`wrote ${path.relative(root, output)} (${doc.pages.length} pages, ${pdf.length} bytes)`);
