// The WebAssembly holds one open vault, so whatever opens, checks or writes one runs here, one at a time.
let queue: Promise<unknown> = Promise.resolve();
export function serial<T>(work: () => Promise<T>): Promise<T> { const next = queue.then(work, work); queue = next.catch(() => {}); return next; }
