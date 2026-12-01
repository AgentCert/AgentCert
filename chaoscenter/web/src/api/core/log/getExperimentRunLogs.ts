import { gql } from '@apollo/client';

export type RunLogCaptureStatus = 'CAPTURING' | 'COMPLETE' | 'PARTIAL';
export type RunLogSource = 'WORKFLOW' | 'EXPERIMENT' | 'RUNNER';

export interface RunLogStream {
  streamID: string;
  source: RunLogSource;
  podName: string;
  namespace: string;
  container: string;
  status: RunLogCaptureStatus;
}

export interface RunLogChunk {
  sequence: number;
  text: string;
  startedAt?: string;
  finishedAt?: string;
}

export interface ExperimentRunLogPage {
  streams: RunLogStream[];
  chunks: RunLogChunk[];
  nextCursor?: string | null;
  hasMore: boolean;
  archived: boolean;
}

export interface GetExperimentRunLogsResponse {
  getExperimentRunLogs: ExperimentRunLogPage;
}

export interface GetExperimentRunLogsRequest {
  projectID: string;
  experimentRunID: string;
  nodeID: string;
  streamID?: string;
  after?: string;
  first: number;
}

export const GET_EXPERIMENT_RUN_LOGS = gql`
  query getExperimentRunLogs(
    $projectID: ID!
    $experimentRunID: ID!
    $nodeID: ID!
    $streamID: ID
    $after: String
    $first: Int
  ) {
    getExperimentRunLogs(
      projectID: $projectID
      experimentRunID: $experimentRunID
      nodeID: $nodeID
      streamID: $streamID
      after: $after
      first: $first
    ) {
      archived
      hasMore
      nextCursor
      streams {
        streamID
        source
        podName
        namespace
        container
        status
      }
      chunks {
        sequence
        text
        startedAt
        finishedAt
      }
    }
  }
`;
