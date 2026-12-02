import React from 'react';
import type { ExperimentRunStatus } from '@api/entities';
import LogsTabView from '@views/ExperimentRunDetailsPanel/Tabs/LogsTab';

interface LogsTabControllerProps {
  workflowRunID: string | undefined;
  podID: string;
  phase: ExperimentRunStatus | undefined;
}

export default function LogsTabController(props: LogsTabControllerProps): React.ReactElement {
  return <LogsTabView {...props} />;
}
