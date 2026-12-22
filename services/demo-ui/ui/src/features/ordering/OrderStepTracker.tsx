import type { SagaStatusResponse } from './types';
import './ordering.css';

type StepStatus = 'pending' | 'current' | 'completed' | 'failed';

const STEPS: { id: string; label: string }[] = [
    { id: 'inventory', label: 'Inventory' },
    { id: 'payment', label: 'Payment' },
    { id: 'order', label: 'Order Created' },
];

// Position of each step in the saga; INIT precedes every step.
const STEP_INDEX: Record<SagaStatusResponse['currentStep'], number> = {
    INIT: -1,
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

interface Props {
    sagaStatus?: SagaStatusResponse['status'];
    currentStep?: SagaStatusResponse['currentStep'];
}

export default function OrderStepTracker({ sagaStatus, currentStep }: Props) {
    return (
        <div className="step-tracker">
            {STEPS.map((step, index) => {
                const status = getStepStatus(index, sagaStatus, currentStep);
                return (
                    <div key={step.id} className="step">
                        <div
                            className={`step__marker step__marker--${status}`}
                            data-testid={`step-${step.id}`}
                            data-status={status}
                        >
                            {status === 'completed' && <span>✓</span>}
                            {status === 'failed' && <span>✕</span>}
                        </div>
                        <div className="spacer">
                            <h3 className={`step__label ${status === 'current' ? 'step__label--current' : ''}`}>
                                {step.label}
                            </h3>
                            {status === 'current' && <p className="step__hint">In progress...</p>}
                        </div>
                    </div>
                );
            })}
        </div>
    );
}
