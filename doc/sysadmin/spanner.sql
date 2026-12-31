-- Copyright 2026 Google LLC
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- You may obtain a copy of the License at
--
--     http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing, software
-- distributed under the License is distributed on an "AS IS" BASIS,
-- WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
-- See the License for the specific language governing permissions and
-- limitations under the License.

-- For a new GoogleSQL database. Object data lives in Bigtable and Cloud Storage.
CREATE SEQUENCE ProjectIdSequence OPTIONS (sequence_kind = 'bit_reversed_positive');

CREATE TABLE Projects (
  ProjectId INT64 DEFAULT (GET_NEXT_SEQUENCE_VALUE(SEQUENCE ProjectIdSequence)),
  Host STRING(MAX) NOT NULL,
  Project STRING(MAX) NOT NULL
) PRIMARY KEY (ProjectId);

CREATE UNIQUE INDEX ProjectsIndex ON Projects(Host, Project);

CREATE TABLE Refs (
  ProjectId INT64 NOT NULL,
  Ref STRING(MAX) NOT NULL,
  UpdateTime TIMESTAMP NOT NULL,
  Target STRING(128),
  CONSTRAINT FK_Refs_ProjectId FOREIGN KEY (ProjectId) REFERENCES Projects (ProjectId)
) PRIMARY KEY (ProjectId, Ref);

CREATE INDEX RefsRefIndex ON Refs(Ref);
