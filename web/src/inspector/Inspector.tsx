import type { ReactElement } from 'react';
import { useSelection } from '../state/selection';
import { InspectorApproval } from './InspectorApproval';
import { InspectorCall } from './InspectorCall';
import { InspectorDetail } from './InspectorDetail';
import { InspectorOverview } from './InspectorOverview';

export function Inspector(): ReactElement {
  const { selected, approval, inspectedCall } = useSelection();

  if (approval !== null) {
    // Remount when the selected approval changes so busy/error state does not
    // leak from the previous card.
    return <InspectorApproval key={approval} approvalKey={approval} />;
  }

  if (inspectedCall !== null) {
    return <InspectorCall callKey={inspectedCall} />;
  }

  return selected === null ? <InspectorOverview /> : <InspectorDetail node={selected} />;
}
