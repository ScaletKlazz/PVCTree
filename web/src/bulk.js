// "全部暂停 / 全部开始 / 全部取消" over the upload list. Items carry resume()/cancel()/hold() that go through the upload limiter.
const ACTIVE = new Set(['uploading', 'queued']); // 'preparing' (folder being planned) is neither paused nor cancelled in bulk
const STOPPED = new Set(['paused', 'error']);
const OPEN = new Set([...ACTIVE, ...STOPPED]);

export function bulkState(items) {
    return {
        canPause: items.some((t) => ACTIVE.has(t.state)),
        canResume: !items.some((t) => ACTIVE.has(t.state)) && items.some((t) => STOPPED.has(t.state)),
        canCancel: items.some((t) => OPEN.has(t.state)),
    };
}

export function pauseAll(items) {
    for (const t of items) {
        if (t.state === 'uploading') t.task.pause();
        else if (t.state === 'queued') t.hold = true, t.holdQueued?.();
    }
}

// items are newest first; resume oldest first so partly uploaded files get the free slots before fresh ones.
export function resumeAll(items) {
    for (const t of [...items].reverse()) if (STOPPED.has(t.state)) t.resume();
}

export function cancelAll(items) {
    for (const t of items) if (OPEN.has(t.state)) t.cancel();
}
