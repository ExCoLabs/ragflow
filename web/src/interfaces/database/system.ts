export interface ILangfuseConfig {
  secret_key: string;
  public_key: string;
  host: string;
  project_id: string;
  project_name: string;
}

export interface ISystemConfig {
  disablePasswordLogin: boolean;
  registerEnabled: number | boolean;
  emailVerificationEnabled: boolean;
  upload_size_limit: number;
  // Network-drive roots for the explorer-path copy button; see source-locate.
  fileLinkRoot?: string;
  fileLinkRoots?: Record<string, string>;
}
