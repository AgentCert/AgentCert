import React from 'react';
import '@testing-library/jest-dom';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useQuery } from '@apollo/client';
import { ExperimentRunStatus } from '@api/entities';
import CustomStepLogController from '../CustomStepLog';

jest.mock('@apollo/client', () => ({ ...jest.requireActual('@apollo/client'), useQuery: jest.fn() }));
jest.mock('@harnessio/uicore', () => ({
  SimpleLogViewer: ({ data }: { data: string }) => <pre>{data}</pre>
}));
jest.mock('@utils', () => ({ getScope: () => ({ projectID: 'project-1' }) }));
jest.mock('@strings', () => ({
  useStrings: () => ({ getString: (key: string, vars?: { page: number }) => (key === 'logPage' ? `Page ${vars?.page}` : key) })
}));

const mockUseQuery = useQuery as jest.Mock;
const startPolling = jest.fn();
const stopPolling = jest.fn();

function mockPage(overrides: Record<string, unknown> = {}): void {
  mockUseQuery.mockReturnValue({
    data: {
      getExperimentRunLogs: {
        archived: false,
        hasMore: false,
        nextCursor: null,
        streams: [],
        chunks: [],
        ...overrides
      }
    },
    loading: false,
    error: undefined,
    refetch: jest.fn(),
    startPolling,
    stopPolling
  });
}

beforeEach(() => {
  jest.clearAllMocks();
});

test('distinguishes a legacy run from a run still waiting for logs', async () => {
  mockPage();
  const { rerender } = render(
    <CustomStepLogController workflowRunID="run-1" podName="node-1" phase={ExperimentRunStatus.COMPLETED} />
  );
  expect(screen.getByText('logArchiveUnavailable')).toBeInTheDocument();
  expect(startPolling).not.toHaveBeenCalled();

  rerender(<CustomStepLogController workflowRunID="run-1" podName="node-1" phase={ExperimentRunStatus.RUNNING} />);
  expect(screen.getByText('logCapturePending')).toBeInTheDocument();
  await waitFor(() => expect(startPolling).toHaveBeenCalledWith(3000));
});

test('reads archived logs after a completed run without polling', () => {
  mockPage({
    archived: true,
    streams: [
      { streamID: 'workflow', source: 'WORKFLOW', podName: 'node-1', container: 'main', status: 'COMPLETE' }
    ],
    chunks: [{ sequence: 0, text: 'experiment finished\n' }]
  });
  render(<CustomStepLogController workflowRunID="run-1" podName="node-1" phase={ExperimentRunStatus.COMPLETED} />);

  expect(screen.getByText('experiment finished')).toBeInTheDocument();
  expect(startPolling).not.toHaveBeenCalled();
});

test('shows partial capture and pages through bounded log chunks', () => {
  const stream = {
    streamID: 'stream-1',
    source: 'WORKFLOW',
    podName: 'node-1',
    namespace: 'litmus',
    container: 'main',
    status: 'PARTIAL'
  };
  mockUseQuery.mockImplementation((_query, options) => {
    const nextPage = options.variables.after === 'cursor-1';
    return {
      data: {
        getExperimentRunLogs: {
          archived: true,
          hasMore: !nextPage,
          nextCursor: nextPage ? 'cursor-2' : 'cursor-1',
          streams: [stream],
          chunks: [{ sequence: nextPage ? 1 : 0, text: nextPage ? 'second line\n' : 'first line\n' }]
        }
      },
      loading: false,
      error: undefined,
      refetch: jest.fn(),
      startPolling,
      stopPolling
    };
  });
  render(<CustomStepLogController workflowRunID="run-1" podName="node-1" phase={ExperimentRunStatus.STOPPED} />);

  expect(screen.getByText('first line')).toBeInTheDocument();
  expect(screen.getByText('logCapturePartial')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'next' }));
  expect(screen.getByText('second line')).toBeInTheDocument();
  expect(screen.queryByText('first line')).not.toBeInTheDocument();
  expect(mockUseQuery.mock.calls[mockUseQuery.mock.calls.length - 1][1].variables).toMatchObject({
    projectID: 'project-1',
    experimentRunID: 'run-1',
    nodeID: 'node-1',
    after: 'cursor-1'
  });
  expect(screen.getByText('Page 2')).toBeInTheDocument();
});

test('does not request logs until the run ID is known', () => {
  mockPage();
  render(<CustomStepLogController workflowRunID={undefined} podName="node-1" phase={ExperimentRunStatus.QUEUED} />);

  expect(mockUseQuery.mock.calls[0][1].skip).toBe(true);
  expect(startPolling).not.toHaveBeenCalled();
});

test('switches pod streams without reusing the previous page cursor', () => {
  mockPage({
    archived: true,
    streams: [
      { streamID: 'workflow', source: 'WORKFLOW', podName: 'node-1', container: 'main', status: 'COMPLETE' },
      { streamID: 'runner', source: 'RUNNER', podName: 'runner-1', container: 'runner', status: 'COMPLETE' }
    ]
  });
  render(<CustomStepLogController workflowRunID="run-1" podName="node-1" phase={ExperimentRunStatus.COMPLETED} />);

  expect(screen.getByText('logEmpty')).toBeInTheDocument();
  fireEvent.change(screen.getByLabelText('logStream'), { target: { value: 'runner' } });
  expect(mockUseQuery.mock.calls[mockUseQuery.mock.calls.length - 1][1].variables).toMatchObject({
    streamID: 'runner',
    after: undefined
  });
});

test('shows a retry action when archived logs cannot be fetched', () => {
  const refetch = jest.fn();
  mockUseQuery.mockReturnValue({
    data: undefined,
    error: new Error('temporary failure'),
    loading: false,
    refetch,
    startPolling,
    stopPolling
  });
  render(<CustomStepLogController workflowRunID="run-1" podName="node-1" phase={ExperimentRunStatus.COMPLETED} />);

  expect(screen.getByText('logErrorMessage')).toBeInTheDocument();
  fireEvent.click(screen.getByRole('button', { name: 'retry' }));
  expect(refetch).toHaveBeenCalledTimes(1);
});
