/**
 * Zero-dependency QR encoder (ISO/IEC 18004 byte mode).
 * Enough for otpauth:// URIs: versions 1–15, error correction M (L if needed).
 * Dark cells are true. The SVG includes the quiet zone scanners expect.
 */

const GF_EXP = new Uint8Array(512);
const GF_LOG = new Uint8Array(256);

(function initField() {
	let x = 1;
	for (let i = 0; i < 255; i++) {
		GF_EXP[i] = x;
		GF_LOG[x] = i;
		x <<= 1;
		if (x & 0x100) x ^= 0x11d;
	}
	for (let i = 255; i < 512; i++) GF_EXP[i] = GF_EXP[i - 255];
})();

function gfMul(a: number, b: number): number {
	if (a === 0 || b === 0) return 0;
	return GF_EXP[GF_LOG[a] + GF_LOG[b]];
}

/** Reed-Solomon remainder. Generator roots are α^0 … α^(nsym-1), as QR requires. */
function rsRemainder(data: number[], nsym: number): number[] {
	let gen = [1];
	for (let i = 0; i < nsym; i++) {
		const next = new Array<number>(gen.length + 1).fill(0);
		const factor = GF_EXP[i];
		for (let j = 0; j < gen.length; j++) {
			next[j] ^= gen[j];
			next[j + 1] ^= gfMul(gen[j], factor);
		}
		gen = next;
	}
	const res = data.concat(new Array<number>(nsym).fill(0));
	for (let i = 0; i < data.length; i++) {
		const coef = res[i];
		if (coef === 0) continue;
		for (let j = 0; j < gen.length; j++) res[i + j] ^= gfMul(gen[j], coef);
	}
	return res.slice(data.length);
}

// [ecc per block, group1 blocks, group1 data codewords, group2 blocks, group2 data codewords]
// Indexed by version (1–15) then ECC level L=0 M=1 Q=2 H=3. Totals match the spec codeword counts.
const BLOCKS: number[][][] = [
	[],
	[[7, 1, 19, 0, 0], [10, 1, 16, 0, 0], [13, 1, 13, 0, 0], [17, 1, 9, 0, 0]],
	[[10, 1, 34, 0, 0], [16, 1, 28, 0, 0], [22, 1, 22, 0, 0], [28, 1, 16, 0, 0]],
	[[15, 1, 55, 0, 0], [26, 1, 44, 0, 0], [18, 2, 17, 0, 0], [22, 2, 13, 0, 0]],
	[[20, 1, 80, 0, 0], [18, 2, 32, 0, 0], [26, 2, 24, 0, 0], [16, 4, 9, 0, 0]],
	[[26, 1, 108, 0, 0], [24, 2, 43, 0, 0], [18, 2, 15, 2, 16], [22, 2, 11, 2, 12]],
	[[18, 2, 68, 0, 0], [16, 4, 27, 0, 0], [24, 4, 19, 0, 0], [28, 4, 15, 0, 0]],
	[[20, 2, 78, 0, 0], [18, 4, 31, 0, 0], [18, 2, 14, 4, 15], [26, 4, 13, 1, 14]],
	[[24, 2, 97, 0, 0], [22, 2, 38, 2, 39], [22, 4, 18, 2, 19], [26, 4, 14, 2, 15]],
	[[30, 2, 116, 0, 0], [22, 3, 36, 2, 37], [20, 4, 16, 4, 17], [24, 4, 12, 4, 13]],
	[[18, 2, 68, 2, 69], [26, 4, 43, 1, 44], [24, 6, 19, 2, 20], [28, 6, 15, 2, 16]],
	[[20, 4, 81, 0, 0], [30, 1, 50, 4, 51], [28, 4, 22, 4, 23], [24, 3, 12, 8, 13]],
	[[24, 2, 92, 2, 93], [22, 6, 36, 2, 37], [26, 4, 20, 6, 21], [28, 7, 14, 4, 15]],
	[[26, 4, 107, 0, 0], [22, 8, 37, 1, 38], [24, 8, 20, 4, 21], [22, 12, 11, 4, 12]],
	[[30, 3, 115, 1, 116], [24, 4, 40, 5, 41], [20, 11, 16, 5, 17], [24, 11, 12, 5, 13]],
	[[22, 5, 87, 1, 88], [24, 5, 41, 5, 42], [30, 5, 24, 7, 25], [24, 11, 12, 7, 13]]
];

const ALIGN: number[][] = [
	[],
	[],
	[6, 18],
	[6, 22],
	[6, 26],
	[6, 30],
	[6, 34],
	[6, 22, 38],
	[6, 24, 42],
	[6, 26, 46],
	[6, 28, 50],
	[6, 30, 54],
	[6, 32, 58],
	[6, 34, 62],
	[6, 26, 46, 66],
	[6, 26, 48, 70]
];

const ECC_M = 1;
const ECC_L = 0;
const MAX_VERSION = 15;

function dataCapacity(version: number, level: number): number {
	const [ecc, b1, d1, b2, d2] = BLOCKS[version][level];
	void ecc;
	return b1 * d1 + b2 * d2;
}

function pushBits(out: number[], value: number, len: number) {
	for (let i = len - 1; i >= 0; i--) out.push((value >>> i) & 1);
}

function encodeBytes(bytes: Uint8Array, version: number, capacityBytes: number): number[] {
	const bits: number[] = [];
	pushBits(bits, 0b0100, 4);
	pushBits(bits, bytes.length, version <= 9 ? 8 : 16);
	for (const b of bytes) pushBits(bits, b, 8);
	const cap = capacityBytes * 8;
	const term = Math.min(4, Math.max(0, cap - bits.length));
	for (let i = 0; i < term; i++) bits.push(0);
	while (bits.length % 8 !== 0) bits.push(0);
	const pads = [0xec, 0x11];
	let p = 0;
	while (bits.length + 8 <= cap) {
		pushBits(bits, pads[p], 8);
		p ^= 1;
	}
	return bits;
}

function bitsToBytes(bits: number[]): number[] {
	const out: number[] = [];
	for (let i = 0; i < bits.length; i += 8) {
		let v = 0;
		for (let b = 0; b < 8; b++) v = (v << 1) | bits[i + b];
		out.push(v);
	}
	return out;
}

function interleave(data: number[], version: number, level: number): number[] {
	const [ecc, n1, d1, n2, d2] = BLOCKS[version][level];
	const blocks: number[][] = [];
	let offset = 0;
	for (let i = 0; i < n1; i++) {
		blocks.push(data.slice(offset, offset + d1));
		offset += d1;
	}
	for (let i = 0; i < n2; i++) {
		blocks.push(data.slice(offset, offset + d2));
		offset += d2;
	}
	const ecBlocks = blocks.map((block) => rsRemainder(block, ecc));
	const out: number[] = [];
	const maxData = Math.max(d1, d2);
	for (let i = 0; i < maxData; i++) {
		for (const block of blocks) if (i < block.length) out.push(block[i]);
	}
	for (let i = 0; i < ecc; i++) {
		for (const block of ecBlocks) out.push(block[i]);
	}
	return out;
}

function maskOf(kind: number, row: number, col: number): boolean {
	switch (kind) {
		case 0:
			return (row + col) % 2 === 0;
		case 1:
			return row % 2 === 0;
		case 2:
			return col % 3 === 0;
		case 3:
			return (row + col) % 3 === 0;
		case 4:
			return (Math.floor(row / 2) + Math.floor(col / 3)) % 2 === 0;
		case 5:
			return ((row * col) % 2) + ((row * col) % 3) === 0;
		case 6:
			return (((row * col) % 2) + ((row * col) % 3)) % 2 === 0;
		default:
			return (((row + col) % 2) + ((row * col) % 3)) % 2 === 0;
	}
}

function formatBits(level: number, mask: number): number {
	// L=01 M=00 Q=11 H=10
	const eccBits = [1, 0, 3, 2][level];
	const data = (eccBits << 3) | mask;
	let rem = data;
	for (let i = 0; i < 10; i++) rem = (rem << 1) ^ ((rem >>> 9) * 0x537);
	return ((data << 10) | (rem & 0x3ff)) ^ 0x5412;
}

function versionBits(version: number): number {
	let rem = version;
	for (let i = 0; i < 12; i++) rem = (rem << 1) ^ ((rem >>> 11) * 0x1f25);
	return (version << 12) | (rem & 0xfff);
}

type Grid = { dark: boolean[][]; func: boolean[][]; size: number };

function blank(version: number): Grid {
	const size = 21 + 4 * (version - 1);
	const dark = Array.from({ length: size }, () => Array<boolean>(size).fill(false));
	const func = Array.from({ length: size }, () => Array<boolean>(size).fill(false));
	return { dark, func, size };
}

function setFunc(g: Grid, row: number, col: number, dark: boolean) {
	g.dark[row][col] = dark;
	g.func[row][col] = true;
}

function finder(g: Grid, top: number, left: number) {
	for (let r = -1; r <= 7; r++) {
		for (let c = -1; c <= 7; c++) {
			const rr = top + r;
			const cc = left + c;
			if (rr < 0 || cc < 0 || rr >= g.size || cc >= g.size) continue;
			const edge = r === 0 || r === 6 || c === 0 || c === 6;
			const core = r >= 2 && r <= 4 && c >= 2 && c <= 4;
			const inFinder = r >= 0 && r <= 6 && c >= 0 && c <= 6;
			setFunc(g, rr, cc, inFinder && (edge || core));
		}
	}
}

function alignment(g: Grid, row: number, col: number) {
	for (let r = -2; r <= 2; r++) {
		for (let c = -2; c <= 2; c++) {
			const dist = Math.max(Math.abs(r), Math.abs(c));
			setFunc(g, row + r, col + c, dist !== 1);
		}
	}
}

function drawFunctionPatterns(g: Grid, version: number) {
	const n = g.size;
	finder(g, 0, 0);
	finder(g, 0, n - 7);
	finder(g, n - 7, 0);
	for (let i = 8; i < n - 8; i++) {
		setFunc(g, 6, i, i % 2 === 0);
		setFunc(g, i, 6, i % 2 === 0);
	}
	const centers = ALIGN[version];
	for (const r of centers) {
		for (const c of centers) {
			// Corner centers sit on the finders. Timing-line centers are real
			// alignment patterns and must replace those timing modules.
			if (overlapsFinder(n, r, c)) continue;
			alignment(g, r, c);
		}
	}
	setFunc(g, n - 8, 8, true);
	// Reserve format-info modules (written after masking; they are not masked).
	for (const [row, col] of formatCoords(n)) g.func[row][col] = true;
	if (version >= 7) {
		for (let i = 0; i < 18; i++) {
			const a = n - 11 + (i % 3);
			const b = Math.floor(i / 3);
			g.func[b][a] = true;
			g.func[a][b] = true;
		}
	}
}

/** Format bit i is the LSB of the 15-bit format word. Coordinates are [row, col]. */
function formatCoords(size: number): [number, number][] {
	const coords: [number, number][] = [];
	for (let i = 0; i <= 5; i++) coords.push([i, 8]);
	coords.push([7, 8]);
	coords.push([8, 8]);
	coords.push([8, 7]);
	for (let i = 9; i < 15; i++) coords.push([8, 14 - i]);
	for (let i = 0; i < 8; i++) coords.push([8, size - 1 - i]);
	for (let i = 8; i < 15; i++) coords.push([size - 15 + i, 8]);
	return coords;
}

function placeData(g: Grid, bits: number[], mask: number) {
	const n = g.size;
	let i = 0;
	let upward = true;
	for (let col = n - 1; col > 0; col -= 2) {
		if (col === 6) col--;
		for (let step = 0; step < n; step++) {
			const row = upward ? n - 1 - step : step;
			for (let k = 0; k < 2; k++) {
				const c = col - k;
				if (g.func[row][c]) continue;
				const bit = i < bits.length && bits[i] === 1;
				i++;
				g.dark[row][c] = maskOf(mask, row, c) ? !bit : bit;
			}
		}
		upward = !upward;
	}
}

function overlapsFinder(size: number, row: number, col: number): boolean {
	const topLeft = row <= 8 && col <= 8;
	const topRight = row <= 8 && col >= size - 9;
	const bottomLeft = row >= size - 9 && col <= 8;
	return topLeft || topRight || bottomLeft;
}

function writeFormat(g: Grid, level: number, mask: number) {
	const bits = formatBits(level, mask);
	const coords = formatCoords(g.size);
	// Two copies, each in LSB-first bit order.
	for (let copy = 0; copy < 2; copy++) {
		for (let i = 0; i < 15; i++) {
			const [row, col] = coords[copy * 15 + i];
			g.dark[row][col] = ((bits >>> i) & 1) === 1;
		}
	}
}

function writeVersion(g: Grid, version: number) {
	if (version < 7) return;
	const bits = versionBits(version);
	const n = g.size;
	for (let i = 0; i < 18; i++) {
		const dark = ((bits >>> i) & 1) === 1;
		const a = n - 11 + (i % 3);
		const b = Math.floor(i / 3);
		g.dark[b][a] = dark;
		g.dark[a][b] = dark;
	}
}

function penalty(g: Grid): number {
	const n = g.size;
	const m = g.dark;
	let score = 0;
	const run = (cells: boolean[]) => {
		let count = 1;
		for (let i = 1; i < cells.length; i++) {
			if (cells[i] === cells[i - 1]) count++;
			else {
				if (count >= 5) score += 3 + (count - 5);
				count = 1;
			}
		}
		if (count >= 5) score += 3 + (count - 5);
	};
	for (let r = 0; r < n; r++) run(m[r]);
	for (let c = 0; c < n; c++) run(m.map((row) => row[c]));
	for (let r = 0; r < n - 1; r++) {
		for (let c = 0; c < n - 1; c++) {
			const v = m[r][c];
			if (v === m[r][c + 1] && v === m[r + 1][c] && v === m[r + 1][c + 1]) score += 3;
		}
	}
	const pattern = [true, false, true, true, true, false, true];
	const finderLike = (cells: boolean[]) => {
		for (let i = 0; i <= cells.length - 7; i++) {
			let ok = true;
			for (let k = 0; k < 7; k++) if (cells[i + k] !== pattern[k]) ok = false;
			if (!ok) continue;
			const before = cells.slice(Math.max(0, i - 4), i).every((b) => !b);
			const after = cells.slice(i + 7, i + 11).every((b) => !b);
			if ((i >= 4 && before) || (i + 11 <= cells.length && after)) score += 40;
		}
	};
	for (let r = 0; r < n; r++) finderLike(m[r]);
	for (let c = 0; c < n; c++) finderLike(m.map((row) => row[c]));
	let dark = 0;
	for (const row of m) for (const cell of row) if (cell) dark++;
	score += 10 * Math.floor(Math.abs(dark / (n * n) - 0.5) / 0.05);
	return score;
}

function build(bytes: Uint8Array, version: number, level: number): boolean[][] {
	const bits = encodeBytes(bytes, version, dataCapacity(version, level));
	const codewords = interleave(bitsToBytes(bits), version, level);
	const dataBits: number[] = [];
	for (const word of codewords) pushBits(dataBits, word, 8);
	let best: boolean[][] | null = null;
	let bestScore = Infinity;
	for (let mask = 0; mask < 8; mask++) {
		const g = blank(version);
		drawFunctionPatterns(g, version);
		placeData(g, dataBits, mask);
		writeFormat(g, level, mask);
		writeVersion(g, version);
		const score = penalty(g);
		if (score < bestScore) {
			bestScore = score;
			best = g.dark;
		}
	}
	return best ?? [];
}

function choose(bytes: Uint8Array): { version: number; level: number } | null {
	for (const level of [ECC_M, ECC_L]) {
		for (let version = 1; version <= MAX_VERSION; version++) {
			const countBits = version <= 9 ? 8 : 16;
			const needed = 4 + countBits + bytes.length * 8;
			if (needed <= dataCapacity(version, level) * 8) return { version, level };
		}
	}
	return null;
}

/** qrMatrix returns the dark/light modules for `text`, or null when it will not fit. */
export function qrMatrix(text: string): boolean[][] | null {
	const bytes = new TextEncoder().encode(text);
	const picked = choose(bytes);
	if (!picked) return null;
	return build(bytes, picked.version, picked.level);
}

/**
 * qrSvg renders `text` as a scannable SVG (white quiet zone, black modules).
 * Returns an empty string when the payload is too long for version 15.
 * The markup is safe to inject with {@html}: `text` is encoded as module
 * coordinates only, and no caller-supplied string is embedded in the SVG.
 */
export function qrSvg(text: string): string {
	const matrix = qrMatrix(text);
	if (!matrix) return '';
	const n = matrix.length;
	const quiet = 4;
	const dim = n + quiet * 2;
	let d = '';
	for (let r = 0; r < n; r++) {
		for (let c = 0; c < n; c++) {
			if (!matrix[r][c]) continue;
			d += `M${c + quiet} ${r + quiet}h1v1h-1z`;
		}
	}
	return (
		`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${dim} ${dim}" shape-rendering="crispEdges" role="img" aria-label="Authenticator setup QR code">` +
		`<rect width="${dim}" height="${dim}" fill="#fff"/>` +
		`<path fill="#000" d="${d}"/>` +
		`</svg>`
	);
}
