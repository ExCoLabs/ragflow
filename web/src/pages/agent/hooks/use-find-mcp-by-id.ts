import { useListMcpServer } from '@/hooks/use-mcp-request';
import { useResourceTenantId } from '../context';

export function useFindMcpById(mcpIds: string[] = []) {
  const resourceTenantId = useResourceTenantId();
  const { data } = useListMcpServer(
    resourceTenantId,
    Boolean(resourceTenantId) || mcpIds.length > 0,
    undefined,
    mcpIds,
  );

  const findMcpById = (id: string) =>
    data.mcp_servers.find((item) => item.id === id);

  return {
    findMcpById,
  };
}
