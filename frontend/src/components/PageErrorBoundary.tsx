import { Component, type ErrorInfo, type ReactNode } from "react";
import { Button } from "@/components/ui/button";
import { logger } from "@/lib/logger";
interface PageErrorBoundaryProps {
    // Changing it (e.g. navigating to another page) clears the error.
    resetKey: string;
    children: ReactNode;
}
interface PageErrorBoundaryState {
    error: Error | null;
}
// Pages are lazy-loaded (AUD-034): if a page chunk fails to load or a page
// throws while rendering, show an error in the content area instead of
// unmounting the whole app. React.lazy caches a failed import, so recovery
// from a load failure is a reload.
export class PageErrorBoundary extends Component<PageErrorBoundaryProps, PageErrorBoundaryState> {
    state: PageErrorBoundaryState = { error: null };
    static getDerivedStateFromError(error: Error): PageErrorBoundaryState {
        return { error };
    }
    componentDidCatch(error: Error, info: ErrorInfo) {
        logger.error(`page failed to render: ${error.message}`);
        console.error("Page failed to render:", error, info.componentStack);
    }
    componentDidUpdate(prevProps: PageErrorBoundaryProps) {
        if (prevProps.resetKey !== this.props.resetKey && this.state.error) {
            this.setState({ error: null });
        }
    }
    render() {
        if (!this.state.error) {
            return this.props.children;
        }
        return (<div className="space-y-3 p-8">
                <p className="text-sm text-destructive">This page failed to load: {this.state.error.message}</p>
                <Button variant="outline" size="sm" onClick={() => window.location.reload()}>
                    Reload
                </Button>
            </div>);
    }
}
