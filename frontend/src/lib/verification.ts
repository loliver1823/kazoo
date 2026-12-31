import { noteCheck } from "@/lib/auto-check";

// "Do the check now" in the queue asks for the browser check; the prompt that
// shows it then opens the page straight away, once. The page comes when the
// next song needs it, which can take as long as the backend keeps the request.
const REQUEST_LASTS = 3 * 60_000;
let requestedAt = 0;

export function requestCheck() {
    noteCheck(false);
    requestedAt = Date.now();
}

export function takeCheckRequest(): boolean {
    const wanted = Date.now() - requestedAt < REQUEST_LASTS;
    requestedAt = 0;
    return wanted;
}
