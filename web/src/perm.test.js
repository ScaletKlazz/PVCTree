import { beforeEach, describe, expect, it } from 'vitest';
import { parseMode, modeString, modeFromBits, bitsFromMode, conflictName, validateChmod } from './perm.js';
import { setLanguage } from './i18n.js';

beforeEach(() => setLanguage('zh-CN'));

describe('mode', () => {
    it('parses octal strings and rejects setuid or junk', () => {
        expect(parseMode('755')).toBe(0o755);
        expect(parseMode('0644')).toBe(0o644);
        expect(parseMode('2775')).toBe(0o2775);
        expect(parseMode('1777')).toBe(0o1777);
        for (const bad of ['4755', '888', '', 'rwx', '77777', '-1']) expect(parseMode(bad)).toBeNull();
    });
    it('renders rwx strings like ls -l', () => {
        expect(modeString(0o755, 'directory')).toBe('drwxr-xr-x');
        expect(modeString(0o644, 'file')).toBe('-rw-r--r--');
        expect(modeString(0o2775, 'directory')).toBe('drwxrwsr-x');
        expect(modeString(0o1777, 'directory')).toBe('drwxrwxrwt');
    });
    it('round-trips checkbox bits', () => {
        const b = bitsFromMode(0o750);
        expect(b).toEqual({ u: [true, true, true], g: [true, false, true], o: [false, false, false] });
        expect(modeFromBits(b)).toBe(0o750);
    });
});

describe('validateChmod', () => {
    it('needs at least one change and valid ids', () => {
        expect(validateChmod({})).toBe('至少修改一项');
        expect(validateChmod({ mode: '755' })).toBe('');
        expect(validateChmod({ uid: '1000' })).toBe('');
        expect(validateChmod({ uid: '-1' })).toBe('UID 必须是 0 到 4294967294 的整数');
        expect(validateChmod({ gid: 'abc' })).toBe('GID 必须是 0 到 4294967294 的整数');
        expect(validateChmod({ mode: '4755' })).toBe('权限必须是 0–7777 的八进制数，且不能设置 setuid');
    });
});

describe('conflictName (preview of the rename policy)', () => {
    it('adds " (n)" before the extension', () => {
        expect(conflictName('a.bin', new Set(['a.bin']))).toBe('a (1).bin');
        expect(conflictName('a.bin', new Set(['a.bin', 'a (1).bin']))).toBe('a (2).bin');
        expect(conflictName('data', new Set(['data']))).toBe('data (1)');
        expect(conflictName('.env', new Set(['.env']))).toBe('.env (1)');
        expect(conflictName('x.tar.gz', new Set(['x.tar.gz']))).toBe('x.tar (1).gz');
        expect(conflictName('free', new Set(['other']))).toBe('free');
    });
});
