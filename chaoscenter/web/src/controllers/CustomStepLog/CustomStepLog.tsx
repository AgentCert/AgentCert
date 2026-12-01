import { useQuery } from '@apollo/client';
import { SimpleLogViewer } from '@harnessio/uicore';
import React from 'react';
import {
  GET_EXPERIMENT_RUN_LOGS,
  GetExperimentRunLogsRequest,
  GetExperimentRunLogsResponse,
  RunLogStream
} from '@api/core';
import { ExperimentRunStatus } from '@api/entities';
import { getScope } from '@utils';
import { useStrings } from '@strings';
import css from '@views/ExperimentRunDetailsPanel/ExperimentRunDetailsPanel.module.scss';

interface CustomStepLogControllerProps {
  workflowRunID: string | undefined;
  podName: string;
  phase: ExperimentRunStatus | undefined;
}

const PAGE_SIZE = 20;
const POLL_INTERVAL_MS = 3000;

function isActiveRun(phase: ExperimentRunStatus | undefined): boolean {
  return phase === ExperimentRunStatus.RUNNING || phase === ExperimentRunStatus.QUEUED || phase === ExperimentRunStatus.NA;
}

function streamLabel(stream: RunLogStream): string {
  return `${stream.source.toLowerCase()}: ${stream.podName} (${stream.container})`;
}

export default function CustomStepLogController({
  workflowRunID,
  podName,
  phase
}: CustomStepLogControllerProps): React.ReactElement {
  const { projectID } = getScope();
  const { getString } = useStrings();
  const [streamID, setStreamID] = React.useState<string>();
  const [pageCursors, setPageCursors] = React.useState<Array<string | undefined>>([undefined]);
  const [pageIndex, setPageIndex] = React.useState(0);
  const [followLive, setFollowLive] = React.useState(true);
  const { data, error, loading, refetch, startPolling, stopPolling } = useQuery<
    GetExperimentRunLogsResponse,
    GetExperimentRunLogsRequest
  >(GET_EXPERIMENT_RUN_LOGS, {
    variables: {
      projectID,
      experimentRunID: workflowRunID ?? '',
      nodeID: podName,
      streamID,
      after: pageCursors[pageIndex],
      first: PAGE_SIZE
    },
    skip: !workflowRunID || !podName,
    fetchPolicy: 'network-only'
  });

  const page = data?.getExperimentRunLogs;
  const activeStream = page?.streams.find(stream => stream.streamID === streamID) ?? page?.streams[0];
  const captureActive = isActiveRun(phase) || activeStream?.status === 'CAPTURING';

  React.useEffect(() => {
    if (workflowRunID && followLive && captureActive && !page?.hasMore && !error) {
      startPolling(POLL_INTERVAL_MS);
    } else {
      stopPolling();
    }
    return () => stopPolling();
  }, [captureActive, error, followLive, page?.hasMore, startPolling, stopPolling, workflowRunID]);

  const nextPage = React.useCallback((): void => {
    const nextCursor = page?.nextCursor;
    if (!page?.hasMore || !nextCursor) return;
    const nextIndex = pageIndex + 1;
    if (pageCursors[nextIndex] === nextCursor) {
      setPageIndex(nextIndex);
    } else if (!pageCursors.includes(nextCursor)) {
      setPageCursors([...pageCursors.slice(0, nextIndex), nextCursor]);
      setPageIndex(nextIndex);
    }
  }, [page?.hasMore, page?.nextCursor, pageCursors, pageIndex]);

  React.useEffect(() => {
    if (!followLive || !captureActive || !page?.hasMore || loading) return;
    const timeout = window.setTimeout(nextPage, 1000);
    return () => window.clearTimeout(timeout);
  }, [captureActive, followLive, loading, nextPage, page?.hasMore]);

  const changeStream = (event: React.ChangeEvent<HTMLSelectElement>): void => {
    setStreamID(event.target.value);
    setPageCursors([undefined]);
    setPageIndex(0);
    setFollowLive(true);
  };

  const logText = page?.chunks.map(chunk => chunk.text).join('') ?? '';
  const emptyText = !page?.archived
    ? captureActive
      ? getString('logCapturePending')
      : getString('logArchiveUnavailable')
    : activeStream?.status === 'CAPTURING'
    ? getString('logCapturePending')
    : getString('logEmpty');

  return (
    <>
      {activeStream && (
        <div className={css.logToolbar}>
          <label htmlFor="run-log-stream">{getString('logStream')}</label>
          <select id="run-log-stream" value={activeStream.streamID} onChange={changeStream}>
            {page?.streams.map(stream => (
              <option key={stream.streamID} value={stream.streamID}>
                {streamLabel(stream)}
              </option>
            ))}
          </select>
          {captureActive && (
            <button type="button" onClick={() => setFollowLive(!followLive)}>
              {getString(followLive ? 'logPauseFollow' : 'logFollowLive')}
            </button>
          )}
        </div>
      )}
      {activeStream?.status === 'PARTIAL' && <div className={css.logWarning}>{getString('logCapturePartial')}</div>}
      {error ? (
        <div className={css.logWarning}>
          {getString('logErrorMessage')}{' '}
          <button type="button" onClick={() => refetch()}>
            {getString('retry')}
          </button>
        </div>
      ) : (
        <SimpleLogViewer loading={loading && !page} data={logText || emptyText} />
      )}
      {(pageIndex > 0 || page?.hasMore) && (
        <div className={css.logToolbar}>
          <button
            type="button"
            disabled={pageIndex === 0 || loading}
            onClick={() => {
              setFollowLive(false);
              setPageIndex(pageIndex - 1);
            }}
          >
            {getString('previous')}
          </button>
          <span>{getString('logPage', { page: pageIndex + 1 })}</span>
          <button type="button" disabled={!page?.hasMore || loading} onClick={nextPage}>
            {getString('next')}
          </button>
        </div>
      )}
    </>
  );
}
