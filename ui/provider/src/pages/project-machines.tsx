import { ProjectBareMetal } from '../components/project-bare-metal';
import { ProjectView } from '../components/machine-views';

/**
 * A customer project's Bare Metal page (project page path `""`): its
 * offerings and grants, the servers reserved for or held by it, and its
 * Machines, each opening ProjectMachineDetail.
 */
export default function ProjectMachines() {
  return <ProjectBareMetal testId="fleet-plugin-project-machines">{(view, project) => <ProjectView view={view} project={project} />}</ProjectBareMetal>;
}
