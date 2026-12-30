// "Do the check now" in the queue asks for the browser check; the prompt that
// shows it then opens the page straight away, once.
let requestedAt = 0;

export function requestCheck() {
    requestedAt = Date.now();
}

export function takeCheckRequest(): boolean {
    const wanted = Date.now() - requestedAt < 60_000;
    requestedAt = 0;
    return wanted;
}
