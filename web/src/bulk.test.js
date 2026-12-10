import { describe, expect, it, vi } from 'vitest';
import { bulkState, pauseAll, resumeAll, cancelAll } from './bulk.js';

const item = (state) => ({ state, task: { pause: vi.fn(), cancel: vi.fn() }, resume: vi.fn(), cancel: vi.fn() });

describe('bulk upload actions', () => {
    it('offers pause while anything uploads or waits, resume when only paused or failed are left', () => {
        expect(bulkState([])).toEqual({ canPause: false, canResume: false, canCancel: false });
        expect(bulkState([item('uploading'), item('done')])).toEqual({ canPause: true, canResume: false, canCancel: true });
        expect(bulkState([item('queued')])).toEqual({ canPause: true, canResume: false, canCancel: true });
        expect(bulkState([item('paused'), item('error')])).toEqual({ canPause: false, canResume: true, canCancel: true });
        expect(bulkState([item('done'), item('cancelled')])).toEqual({ canPause: false, canResume: false, canCancel: false });
    });

    it('pause all pauses uploads and holds queued ones so they do not start', () => {
        const xs = [item('uploading'), item('queued'), item('done')];
        pauseAll(xs);
        expect(xs[0].task.pause).toHaveBeenCalled();
        expect(xs[1].hold).toBe(true); // a queued item is taken out of the queue and shown as paused
        expect(xs[2].task.pause).not.toHaveBeenCalled();
    });

    it('resume all re-queues paused and failed uploads through the limiter', () => {
        const xs = [item('paused'), item('error'), item('done'), item('uploading')];
        resumeAll(xs);
        expect(xs[0].resume).toHaveBeenCalled();
        expect(xs[1].resume).toHaveBeenCalled();
        expect(xs[2].resume).not.toHaveBeenCalled();
        expect(xs[3].resume).not.toHaveBeenCalled();
    });

    it('resume all keeps the original order: the list is newest first, so the oldest (furthest along) resumes first', () => {
        const order = [];
        const mk = (name) => ({ state: 'paused', resume: () => order.push(name) });
        resumeAll([mk('new'), mk('mid'), mk('old')]);
        expect(order).toEqual(['old', 'mid', 'new']);
    });

    it('cancel all cancels everything that is not finished', () => {
        const xs = [item('uploading'), item('queued'), item('paused'), item('error'), item('done')];
        cancelAll(xs);
        expect(xs.slice(0, 4).every((x) => x.cancel.mock.calls.length === 1)).toBe(true);
        expect(xs[4].cancel).not.toHaveBeenCalled();
    });
});
