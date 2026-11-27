/*
 * Small QR encoder for the Yandex device-code link.
 *
 * Fixed QR version 3, error-correction level L, mask 0. The device
 * verification URL is short (well below the 53-byte capacity), and keeping the
 * version fixed makes this dependency-free encoder small enough to audit. The
 * matrix is checked against a reference encoder in the frontend tests.
 */
(function (root, factory) {
  const api = factory();
  if (typeof module === "object" && module.exports) module.exports = api;
  else root.CloudFerryQR = api;
})(typeof window !== "undefined" ? window : globalThis, function () {
  "use strict";

  const SIZE = 29;
  const DATA_CODEWORDS = 55;
  const ECC_CODEWORDS = 15;
  const MAX_BYTES = 53;

  const EXP = new Uint8Array(512);
  const LOG = new Uint8Array(256);
  (function initGF() {
    let x = 1;
    for (let i = 0; i < 255; i++) {
      EXP[i] = x;
      LOG[x] = i;
      x <<= 1;
      if (x & 0x100) x ^= 0x11d;
    }
    for (let i = 255; i < EXP.length; i++) EXP[i] = EXP[i - 255];
  })();

  function gfMul(a, b) {
    if (a === 0 || b === 0) return 0;
    return EXP[LOG[a] + LOG[b]];
  }

  const GENERATOR = (function generator() {
    let g = [1];
    for (let i = 0; i < ECC_CODEWORDS; i++) {
      const next = new Array(g.length + 1).fill(0);
      for (let j = 0; j < g.length; j++) {
        next[j] ^= g[j];
        next[j + 1] ^= gfMul(g[j], EXP[i]);
      }
      g = next;
    }
    return g;
  })();

  function reedSolomon(data) {
    const message = data.concat(new Array(ECC_CODEWORDS).fill(0));
    for (let i = 0; i < data.length; i++) {
      const factor = message[i];
      if (!factor) continue;
      for (let j = 0; j < GENERATOR.length; j++) {
        message[i + j] ^= gfMul(GENERATOR[j], factor);
      }
    }
    return message.slice(data.length);
  }

  function utf8(text) {
    if (typeof TextEncoder !== "undefined") return Array.from(new TextEncoder().encode(text));
    return Array.from(unescape(encodeURIComponent(text)), (ch) => ch.charCodeAt(0));
  }

  function dataCodewords(text) {
    const bytes = utf8(text);
    if (!bytes.length || bytes.length > MAX_BYTES) throw new Error("QR data does not fit version 3-L");
    const bits = [];
    const put = (value, length) => {
      for (let i = length - 1; i >= 0; i--) bits.push((value >>> i) & 1);
    };
    put(0b0100, 4); // byte mode
    put(bytes.length, 8); // versions 1-9 use an 8-bit character count
    for (const byte of bytes) put(byte, 8);
    for (let i = 0; i < 4 && bits.length < DATA_CODEWORDS * 8; i++) bits.push(0);
    // Match the reference encoder's byte-aligned padding: it emits one whole
    // zero byte rather than an empty pad when the stream already ends on a
    // codeword boundary.
    if (bits.length % 8 === 0) bits.push(0, 0, 0, 0, 0, 0, 0, 0);
    while (bits.length % 8) bits.push(0);
    const data = [];
    for (let i = 0; i < bits.length; i += 8) {
      let value = 0;
      for (let j = 0; j < 8; j++) value = (value << 1) | bits[i + j];
      data.push(value);
    }
    const pads = [0xec, 0x11];
    for (let i = 0; data.length < DATA_CODEWORDS; i++) data.push(pads[i % 2]);
    return data;
  }

  function formatBits() {
    const data = (1 << 3) | 0; // ECC L (01), mask 0
    let remainder = data;
    for (let i = 0; i < 10; i++) remainder = (remainder << 1) ^ ((remainder >>> 9) * 0x537);
    return ((data << 10) | remainder) ^ 0x5412;
  }

  function makeMatrix(text) {
    const data = dataCodewords(text);
    const codewords = data.concat(reedSolomon(data));
    const bytes = [];
    for (const codeword of codewords) {
      for (let i = 7; i >= 0; i--) bytes.push((codeword >>> i) & 1);
    }

    const matrix = Array.from({ length: SIZE }, () => new Array(SIZE).fill(null));
    const fixed = Array.from({ length: SIZE }, () => new Array(SIZE).fill(false));
    const setFixed = (x, y, dark) => {
      if (x < 0 || y < 0 || x >= SIZE || y >= SIZE) return;
      matrix[y][x] = !!dark;
      fixed[y][x] = true;
    };

    for (const [originX, originY] of [[0, 0], [SIZE - 7, 0], [0, SIZE - 7]]) {
      for (let dy = -1; dy <= 7; dy++) {
        for (let dx = -1; dx <= 7; dx++) {
          const x = originX + dx;
          const y = originY + dy;
          if (x < 0 || y < 0 || x >= SIZE || y >= SIZE) continue;
          const inside = dx >= 0 && dx < 7 && dy >= 0 && dy < 7;
          const dark = inside && (dx === 0 || dx === 6 || dy === 0 || dy === 6 || (dx >= 2 && dx <= 4 && dy >= 2 && dy <= 4));
          setFixed(x, y, dark);
        }
      }
    }

    for (let i = 8; i < SIZE - 8; i++) {
      setFixed(i, 6, i % 2 === 0);
      setFixed(6, i, i % 2 === 0);
    }

    // Version 3 has one alignment pattern, at (22, 22).
    for (let dy = -2; dy <= 2; dy++) {
      for (let dx = -2; dx <= 2; dx++) {
        setFixed(22 + dx, 22 + dy, Math.max(Math.abs(dx), Math.abs(dy)) === 0 || Math.max(Math.abs(dx), Math.abs(dy)) === 2);
      }
    }
    setFixed(8, SIZE - 8, true);

    const formatPositions = [];
    for (let i = 0; i < 6; i++) formatPositions.push([8, i]);
    formatPositions.push([8, 7], [8, 8], [7, 8]);
    for (let i = 9; i < 15; i++) formatPositions.push([14 - i, 8]);
    for (let i = 0; i < 8; i++) formatPositions.push([SIZE - 1 - i, 8]);
    for (let i = 8; i < 15; i++) formatPositions.push([8, SIZE - 15 + i]);
    for (const [x, y] of formatPositions) setFixed(x, y, false);

    let bitIndex = 0;
    for (let right = SIZE - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5;
      for (let vertical = 0; vertical < SIZE; vertical++) {
        for (let offset = 0; offset < 2; offset++) {
          const x = right - offset;
          const upwards = ((right & 2) === 0) ^ (x < 6);
          const y = upwards ? SIZE - 1 - vertical : vertical;
          if (fixed[y][x]) continue;
          let dark = bitIndex < bytes.length ? bytes[bitIndex] === 1 : false;
          if ((x + y) % 2 === 0) dark = !dark;
          matrix[y][x] = dark;
          bitIndex += 1;
        }
      }
    }

    const bits = formatBits();
    const bit = (index) => ((bits >>> index) & 1) !== 0;
    for (let i = 0; i < 6; i++) setFixed(8, i, bit(i));
    setFixed(8, 7, bit(6));
    setFixed(8, 8, bit(7));
    setFixed(7, 8, bit(8));
    for (let i = 9; i < 15; i++) setFixed(14 - i, 8, bit(i));
    for (let i = 0; i < 8; i++) setFixed(SIZE - 1 - i, 8, bit(i));
    for (let i = 8; i < 15; i++) setFixed(8, SIZE - 15 + i, bit(i));
    setFixed(8, SIZE - 8, true);

    return matrix.map((row) => row.map((value) => (value ? 1 : 0)));
  }

  function svg(text, options = {}) {
    const matrix = makeMatrix(text);
    const quiet = 4;
    const size = Math.max(96, Math.min(260, Number(options.size) || 168));
    const total = SIZE + quiet * 2;
    const paths = [];
    for (let y = 0; y < SIZE; y++) {
      for (let x = 0; x < SIZE; x++) {
        if (matrix[y][x]) paths.push(`M${x + quiet} ${y + quiet}h1v1h-1z`);
      }
    }
    return `<svg xmlns="http://www.w3.org/2000/svg" width="${size}" height="${size}" viewBox="0 0 ${total} ${total}" role="img" aria-hidden="true" shape-rendering="crispEdges"><rect width="${total}" height="${total}" fill="#fff"/><path d="${paths.join("")}" fill="#111"/></svg>`;
  }

  return { matrix: makeMatrix, svg, maxBytes: MAX_BYTES };
});
