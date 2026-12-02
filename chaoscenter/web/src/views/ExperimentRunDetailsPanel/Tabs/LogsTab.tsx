import { Color, FontVariation } from '@harnessio/design-system';
import { Container, Layout, Text } from '@harnessio/uicore';
import React from 'react';
import type { ExperimentRunStatus } from '@api/entities';
import { useStrings } from '@strings';
import CustomStepLogController from '@controllers/CustomStepLog';
import css from '../ExperimentRunDetailsPanel.module.scss';

interface LogsTabViewProps {
  workflowRunID: string | undefined;
  podID: string;
  phase: ExperimentRunStatus | undefined;
}

export default function LogsTabView({
  workflowRunID,
  podID,
  phase
}: LogsTabViewProps): React.ReactElement {
  const { getString } = useStrings();

  function getLogController(): React.ReactElement {
    return (
      <CustomStepLogController
        workflowRunID={workflowRunID}
        podName={podID}
        phase={phase}
      />
    );
  }

  return (
    <Layout.Vertical spacing={'medium'} flex={{ alignItems: 'flex-start' }}>
      <Container width="100%" className={css.simpleLogViewerContainer}>
        <Text font={{ variation: FontVariation.BODY }} color={Color.WHITE} padding="small" border>
          {getString('consoleLogs')}
        </Text>
        {getLogController()}
      </Container>
    </Layout.Vertical>
  );
}
