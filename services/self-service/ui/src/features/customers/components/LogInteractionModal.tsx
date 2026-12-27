import { useState } from 'react';
import { useLogInteraction } from '../api';
import { Loader2 } from 'lucide-react';
import { Modal } from '../../../components/dialogs/Modal';
import { saveErrorMessage } from '../../../lib/saveError';
import { FormField } from '../../../components/form/FormField';
import { Button } from '../../../components/button/Button';

interface LogInteractionModalProps {
    customerId: string;
    onClose: () => void;
}

export default function LogInteractionModal({ customerId, onClose }: LogInteractionModalProps) {
    const logInteractionMutation = useLogInteraction();

    const [type, setType] = useState('Call');
    const [channel, setChannel] = useState('Phone');
    const [description, setDescription] = useState('');
    const [agentId, setAgentId] = useState('admin-1'); // Default logic needed
    const [error, setError] = useState<string | null>(null);

    const handleSubmit = async (e: React.FormEvent) => {
        e.preventDefault();
        setError(null);

        try {
            await logInteractionMutation.mutateAsync({
                id: crypto.randomUUID(),
                customerId,
                interactionDate: new Date().toISOString(),
                channel,
                type,
                description,
                agentId
            });
            onClose();
        } catch (err) {
            setError(saveErrorMessage(err, 'Failed to log interaction.'));
        }
    };

    return (
        <Modal open onClose={onClose} title="Log Interaction">
            <form onSubmit={handleSubmit}>
                <div className="form-grid">
                    <FormField label="Type" htmlFor="int-type">
                        <input
                            id="int-type"
                            type="text"
                            value={type}
                            onChange={(e) => setType(e.target.value)}
                            placeholder="e.g. Call, Email, Ticket"
                            required
                        />
                    </FormField>
                    <FormField label="Channel" htmlFor="int-channel">
                        <input
                            id="int-channel"
                            type="text"
                            value={channel}
                            onChange={(e) => setChannel(e.target.value)}
                            placeholder="e.g. Phone, Web, App"
                            required
                        />
                    </FormField>
                    <FormField label="Agent ID" htmlFor="int-agent">
                        <input
                            id="int-agent"
                            type="text"
                            value={agentId}
                            onChange={(e) => setAgentId(e.target.value)}
                            required
                        />
                    </FormField>
                    <FormField label="Description" htmlFor="int-desc" full>
                        <textarea
                            id="int-desc"
                            value={description}
                            onChange={(e) => setDescription(e.target.value)}
                            rows={4}
                            required
                        />
                    </FormField>
                </div>

                {error && <p className="modal-error" role="alert">{error}</p>}

                <div className="modal-actions">
                    <Button variant="secondary" onClick={onClose}>Cancel</Button>
                    <Button variant="primary" type="submit" disabled={logInteractionMutation.isPending}>
                        {logInteractionMutation.isPending && <Loader2 className="spin" size={16} />}
                        Log Interaction
                    </Button>
                </div>
            </form>
        </Modal>
    );
}
