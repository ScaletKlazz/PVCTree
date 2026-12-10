import { describe, expect, it } from 'vitest';
import { SpeedMeter, formatSpeed, etaSeconds } from './speed.js';

describe('formatSpeed', () => {
    it('picks the unit automatically (binary, like the sizes shown next to it)', () => {
        expect(formatSpeed(0)).toBe('0 B/s');
        expect(formatSpeed(512)).toBe('512 B/s');
        expect(formatSpeed(1536)).toBe('1.5 KiB/s');
        expect(formatSpeed(20 * 1024)).toBe('20 KiB/s');
        expect(formatSpeed(3.25 * 1024 * 1024)).toBe('3.3 MiB/s');
        expect(formatSpeed(120 * 1024 * 1024)).toBe('120 MiB/s');
        expect(formatSpeed(2.5 * 1024 ** 3)).toBe('2.5 GiB/s');
        expect(formatSpeed(-5)).toBe('0 B/s');
        expect(formatSpeed(NaN)).toBe('');
    });
});

describe('SpeedMeter', () => {
    it('averages over a sliding window, not since the start', () => {
        const m = new SpeedMeter(3000);
        m.sample(0, 0);
        m.sample(1000, 1 << 20);
        m.sample(2000, 2 << 20);
        expect(m.rate(2000)).toBe(1 << 20); // 1 MiB/s
        m.sample(5000, 2 << 20); // stalled for 3 s
        expect(m.rate(5000)).toBe(0);
    });

    it('is unknown (null) until it has two samples a moment apart', () => {
        const m = new SpeedMeter();
        expect(m.rate(0)).toBeNull();
        m.sample(0, 0);
        m.sample(100, 1000);
        expect(m.rate(100)).toBeNull(); // too short to be meaningful
    });

    it('restarts when bytes go backwards (a failed part was rolled back)', () => {
        const m = new SpeedMeter(3000);
        m.sample(0, 0);
        m.sample(1000, 4 << 20);
        m.sample(1500, 3 << 20);
        expect(m.rate(1500)).toBeNull();
        m.sample(2500, 4 << 20);
        expect(m.rate(2500)).toBe(1 << 20);
    });

    it('reset clears it (pause / resume)', () => {
        const m = new SpeedMeter();
        m.sample(0, 0);
        m.sample(1000, 1000);
        m.reset();
        expect(m.rate(1000)).toBeNull();
    });
});

describe('etaSeconds', () => {
    it('uses bytes for big files', () => {
        expect(etaSeconds({ sent: 50, total: 150, speed: 10 })).toBe(10);
    });
    it('many tiny files: the per-file rate decides, not the byte rate', () => {
        // 30000 one-byte files at 10 files/s: 2970 s for the 29700 left (the byte rate would say ~3700 s)
        const g = { sent: 300, total: 30000, speed: 8, done: 300, count: 30000, fileRate: 10 };
        expect(etaSeconds(g)).toBe(2970);
    });
    it('no rate yet: unknown', () => {
        expect(etaSeconds({ sent: 0, total: 10, speed: 0 })).toBeNull();
    });
});
