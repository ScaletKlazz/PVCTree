// Helpers for the chmod/chown dialog and the conflict-policy preview (docs/design-move-copy-chmod.md).
import { tr } from './i18n.js';

// Octal permission bits plus setgid (02000) and sticky (01000); setuid is refused to avoid privilege escalation.
export function parseMode(s) {
    if (!/^[0-7]{1,4}$/.test(String(s))) return null;
    const m = parseInt(s, 8);
    return m & 0o4000 ? null : m;
}

export function modeString(mode, type) {
    const t = type === 'directory' ? 'd' : type === 'symlink' ? 'l' : '-';
    const bit = (m, c) => (mode & m ? c : '-');
    const x = (m, special, on, off) => (mode & special ? (mode & m ? on : off) : bit(m, 'x'));
    return t + bit(0o400, 'r') + bit(0o200, 'w') + x(0o100, 0o4000, 's', 'S')
        + bit(0o040, 'r') + bit(0o020, 'w') + x(0o010, 0o2000, 's', 'S')
        + bit(0o004, 'r') + bit(0o002, 'w') + x(0o001, 0o1000, 't', 'T');
}

export function bitsFromMode(mode) {
    const tri = (shift) => [!!(mode & (4 << shift)), !!(mode & (2 << shift)), !!(mode & (1 << shift))];
    return { u: tri(6), g: tri(3), o: tri(0) };
}

export function modeFromBits(b, special = 0) {
    const tri = (a, shift) => ((a[0] ? 4 : 0) | (a[1] ? 2 : 0) | (a[2] ? 1 : 0)) << shift;
    return special | tri(b.u, 6) | tri(b.g, 3) | tri(b.o, 0);
}

const ID = /^\d{1,10}$/;
const okId = (v) => ID.test(String(v)) && Number(v) <= 4294967294;

export function validateChmod({ mode, uid, gid }) {
    const has = (v) => v !== undefined && v !== null && v !== '';
    if (!has(mode) && !has(uid) && !has(gid)) return tr('atLeastOne');
    if (has(mode) && parseMode(mode) === null) return tr('invalidOctal');
    if (has(uid) && !okId(uid)) return tr('invalidId', { id: 'UID' });
    if (has(gid) && !okId(gid)) return tr('invalidId', { id: 'GID' });
    return '';
}

// Same rule as the server's "rename" policy: " (n)" before the last extension; dotfiles keep their name as the stem.
export function conflictName(name, taken) {
    if (!taken.has(name)) return name;
    const dot = name.lastIndexOf('.');
    const stem = dot > 0 ? name.slice(0, dot) : name;
    const ext = dot > 0 ? name.slice(dot) : '';
    for (let n = 1; ; n++) {
        const c = `${stem} (${n})${ext}`;
        if (!taken.has(c)) return c;
    }
}
