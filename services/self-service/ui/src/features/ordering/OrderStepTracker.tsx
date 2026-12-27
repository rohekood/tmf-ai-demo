import type { SagaStatusResponse } from './types';
import './ordering.css';

type StepStatus = 'pending' | 'current' | 'completed' | 'failed';

const STEPS: { id: string; label: string }[] = [
    { id: 'inventory', label: 'Inventory' },
    { id: 'payment', label: 'Payment' },
    { id: 'order', label: 'Order Created' },
];

// Position of each step in the saga; INIT precedes every step.
// ORDER_HOLD (a referred checkout's order is stored held, then reviewed) also precedes every step.
const STEP_INDEX: Record<SagaStatusResponse['currentStep'], number> = {
    INIT: -1,
    ORDER_HOLD: -1,
    INVENTORY: 0,
    PAYMENT: 1,
    ORDER_CREATION: 2,
};

/**
 * Progress comes from POCV's (status, currentStep): steps before currentStep are
 * completed, currentStep is in progress, and the rest are pending. COMPLETED
 * completes every step. FAILED, COMPENSATING and TIMED_OUT mark currentStep as the step that
 * failed (a declined payment leaves currentStep at PAYMENT through compensation).
 */
function getStepStatus(
    index: number,
    sagaStatus: SagaStatusResponse['status'] | undefined,
    currentStep: SagaStatusResponse['currentStep'] | undefined,
): StepStatus {
    if (!sagaStatus || !currentStep) return 'pending';
    if (sagaStatus === 'COMPLETED') return 'completed';

    const at = STEP_INDEX[currentStep];
    if (index < at) return 'completed';
    if (index > at) return 'pending';
    return sagaStatus === 'FAILED' || sagaStatus === 'COMPENSATING' || sagaStatus === 'TIMED_OUT' ? 'failed' : 'current';
}

const STATUS_TEXT: Record<StepStatus, string> = {
    pending: 'pending',
    current: 'in progress',
    completed: 'completed',
    failed: 'failed',
};

/** One sentence for the polite live region: what the order is doing right now. */
function summarize(statuses: StepStatus[]): string {
    if (statuses.every((s) => s === 'completed')) return 'Order complete: all steps completed.';
    const failed = statuses.indexOf('failed');
    if (failed >= 0) return `${STEPS[failed].label} step failed.`;
    const current = statuses.indexOf('current');
    if (current >= 0) return `${STEPS[current].label} step in progress.`;
    return 'Order received; waiting to start.';
}

interface Props {
    sagaStatus?: SagaStatusResponse['status'];
    currentStep?: SagaStatusResponse['currentStep'];
}

export default function OrderStepTracker({ sagaStatus, currentStep }: Props) {
    const statuses = STEPS.map((_, index) => getStepStatus(index, sagaStatus, currentStep));
    return (
        <div className="step-tracker">
            <p className="sr-only" aria-live="polite" aria-atomic="true" data-testid="step-live-region">
                {sagaStatus === 'HELD' ? 'Order is under review: waiting for approval.' : summarize(statuses)}
            </p>
            {STEPS.map((step, index) => {
                const status = statuses[index];
                return (
                    <div key={step.id} className="step">
                        <div
                            className={`step__marker step__marker--${status}`}
                            data-testid={`step-${step.id}`}
                            data-status={status}
                        >
                            {status === 'completed' && <span aria-hidden="true">✓</span>}
                            {status === 'failed' && <span aria-hidden="true">✕</span>}
                        </div>
                        <div className="spacer">
                            <h3 className={`step__label ${status === 'current' ? 'step__label--current' : ''}`}>
                                {step.label}
                                <span className="sr-only">{`: ${STATUS_TEXT[status]}`}</span>
                            </h3>
                            {/* Visible-only hint: the sr-only status in the heading already conveys it. */}
                            {status === 'current' && (
                                <p className="step__hint" aria-hidden="true">
                                    In progress...
                                </p>
                            )}
                        </div>
                    </div>
                );
            })}
        </div>
    );
}
