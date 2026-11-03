// Typing placeholder: types each text, pauses, deletes it, moves on to the
// next, and restarts from the first text when the list changes.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import { useTypingEffect } from '@/hooks/useTypingEffect'

const A = ['ab', 'cd']
const B = ['xyz']
const ONE = ['a']

beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

function frames(result: { current: string }, steps: number, ms: number): string[] {
    const seen: string[] = []
    for (let i = 0; i < steps; i++) {
        act(() => { vi.advanceTimersByTime(ms) })
        seen.push(result.current)
    }
    return seen
}

describe('useTypingEffect', () => {
    it('types, pauses, deletes and moves on to the next text', () => {
        const { result } = renderHook(() => useTypingEffect(A, 10, 10, 100))
        expect(result.current).toBe('')
        expect(frames(result, 2, 10)).toEqual(['a', 'ab'])
        // Holds the full text for the pause, then deletes.
        expect(frames(result, 9, 10)).toEqual(Array(9).fill('ab'))
        act(() => { vi.advanceTimersByTime(10) })
        expect(frames(result, 2, 10)).toEqual(['a', ''])
        // Next text, typed from the start.
        expect(frames(result, 2, 10)).toEqual(['c', 'cd'])
    })

    it('wraps around to the first text after the last one', () => {
        const { result } = renderHook(() => useTypingEffect(ONE, 10, 10, 50))
        const seen = frames(result, 20, 10)
        expect(seen).toContain('a')
        expect(seen.filter((s) => s === '').length).toBeGreaterThan(0)
        expect(seen.lastIndexOf('a')).toBeGreaterThan(seen.indexOf(''))
    })

    it('restarts from the first text when the list changes', () => {
        const { result, rerender } = renderHook(({ texts }) => useTypingEffect(texts, 10, 10, 100), {
            initialProps: { texts: A },
        })
        frames(result, 2, 10)
        expect(result.current).toBe('ab')
        rerender({ texts: B })
        expect(result.current).toBe('')
        expect(frames(result, 3, 10)).toEqual(['x', 'xy', 'xyz'])
    })
})
