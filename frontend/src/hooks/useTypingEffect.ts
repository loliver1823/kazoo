import { useState, useEffect } from 'react';
export function useTypingEffect(texts: string[], typingSpeed: number = 50, deletingSpeed: number = 50, pauseDuration: number = 1500) {
    const [displayedText, setDisplayedText] = useState('');
    const [isDeleting, setIsDeleting] = useState(false);
    const [textIndex, setTextIndex] = useState(0);
    // A new text list restarts the animation (reset during render). Keyed by
    // content so a caller passing a fresh but equal array cannot loop.
    const textsKey = JSON.stringify(texts);
    const [shownKey, setShownKey] = useState(textsKey);
    if (shownKey !== textsKey) {
        setShownKey(textsKey);
        setDisplayedText("");
        setIsDeleting(false);
        setTextIndex(0);
    }
    // Fully deleted: move on to typing the next text (during render).
    if (isDeleting && displayedText === '' && shownKey === textsKey) {
        setIsDeleting(false);
        setTextIndex((prev) => (prev + 1) % texts.length);
    }
    useEffect(() => {
        const currentText = texts[textIndex % texts.length];
        let timer: ReturnType<typeof setTimeout>;
        if (isDeleting) {
            timer = setTimeout(() => {
                setDisplayedText((prev) => prev.substring(0, prev.length - 1));
            }, deletingSpeed);
        }
        else {
            timer = setTimeout(() => {
                setDisplayedText((prev) => currentText.substring(0, prev.length + 1));
            }, typingSpeed);
        }
        if (!isDeleting && displayedText === currentText) {
            clearTimeout(timer);
            timer = setTimeout(() => setIsDeleting(true), pauseDuration);
        }
        return () => clearTimeout(timer);
    }, [displayedText, isDeleting, textIndex, texts, typingSpeed, deletingSpeed, pauseDuration]);
    return displayedText;
}
