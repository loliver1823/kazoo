// Debug log page: shows what was logged before it opened, follows new
// entries live, and empties on Clear.
import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, screen, cleanup, act, fireEvent } from '@testing-library/react'
import { createElement } from 'react'

vi.mock('@/hooks/useDownloadQueueData', () => ({
    useDownloadQueueData: () => ({
        queue: [], queued_count: 0, completed_count: 0, failed_count: 0, skipped_count: 0,
    }),
}))
vi.mock('../../../wailsjs/go/main/App', () => ({ ExportFailedDownloads: vi.fn() }))
vi.mock('@/lib/toast-with-sound', () => ({ toastWithSound: { success: vi.fn(), info: vi.fn(), error: vi.fn() } }))

import { DebugLoggerPage } from '@/components/DebugLoggerPage'
import { logger } from '@/lib/logger'

afterEach(() => {
    cleanup()
    logger.clear()
})

describe('DebugLoggerPage', () => {
    it('lists earlier and live log entries and clears them', () => {
        logger.info('before mount')
        render(createElement(DebugLoggerPage))
        expect(screen.getByText('before mount')).toBeInTheDocument()

        act(() => { logger.error('after mount') })
        expect(screen.getByText('after mount')).toBeInTheDocument()
        expect(screen.getByText('before mount')).toBeInTheDocument()

        fireEvent.click(screen.getByText('Clear'))
        expect(screen.queryByText('before mount')).toBeNull()
        expect(screen.getByText('no logs yet...')).toBeInTheDocument()
    })
})
