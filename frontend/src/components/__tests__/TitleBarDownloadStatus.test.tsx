import { render, screen } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { TitleBarDownloadStatus } from '@/components/TitleBarDownloadStatus';
import { formatWait } from '@/lib/wait';

let info: Record<string, unknown> = {};
vi.mock('@/hooks/useDownloadQueueData', () => ({ useDownloadQueueData: () => info }));

describe('TitleBarDownloadStatus', () => {
    beforeEach(() => { info = { queue: [] }; });

    it('shows nothing when nothing is queued', () => {
        const { container } = render(<TitleBarDownloadStatus />);
        expect(container).toBeEmptyDOMElement();
    });

    it('shows no countdown while a track is downloading', () => {
        info = { queue: [{ status: 'downloading' }, { status: 'queued' }], cooldown: false, current_speed: 2.4 };
        render(<TitleBarDownloadStatus />);
        expect(screen.getByText('Downloading… 2.4 MB/s')).toBeInTheDocument();
    });

    it('counts down when every queued track is waiting', () => {
        info = { queue: [{ status: 'queued' }], cooldown: true, cooldown_secs: 2400 };
        render(<TitleBarDownloadStatus />);
        expect(screen.getByText('Waiting for a source · 40m')).toBeInTheDocument();
    });

    it('formats waits', () => {
        expect([30, 60, 61, 3600, 6120].map(formatWait)).toEqual(['under a minute', '1m', '2m', '1h', '1h 42m']);
    });
});
