import { ProjectBareMetal } from '../components/project-bare-metal';
import { MachineDetail } from '../components/machine-views';
import { useParams } from 'react-router';

/** One Machine on its customer project's page (project page path `:namespace/:machineName`). */
export default function ProjectMachineDetail() {
  const { namespace = 'default', machineName = '' } = useParams();
  return (
    <ProjectBareMetal testId="fleet-plugin-project-machine-detail">
      {(view, project) => <MachineDetail view={view} project={project} namespace={namespace} name={machineName} />}
    </ProjectBareMetal>
  );
}
