import { Images } from '@/constants/common';
import { restAPIv1 } from '@/utils/api';
import {
  downloadFileFromBlob,
  parseContentDispositionFilename,
} from '@/utils/file-util';
import request from '@/utils/request';
import { useCallback } from 'react';
import { useTranslation } from 'react-i18next';
import { useParams, useSearchParams } from 'react-router';
// import Docx from './docx';
// import Excel from './excel';
// import Image from './image';
// import Md from './md';
// import Pdf from './pdf';
// import Text from './text';

import { DocPreviewer } from '@/components/document-preview/doc-preview';
import { EmlPreviewer } from '@/components/document-preview/eml-preview';
import { EpubPreviewer } from '@/components/document-preview/epub-preview';
import { ExcelCsvPreviewer } from '@/components/document-preview/excel-preview';
import { HtmlPreviewer } from '@/components/document-preview/html-preview';
import { ImagePreviewer } from '@/components/document-preview/image-preview';
import Md from '@/components/document-preview/md';
import PdfPreview from '@/components/document-preview/pdf-preview';
import { PptPreviewer } from '@/components/document-preview/ppt-preview';
import { TxtPreviewer } from '@/components/document-preview/txt-preview';
import { CadPreview } from '@/ee/components/document-preview/cad-preview';
import { VisioPreview } from '@/ee/components/document-preview/visio-preview';
import CSVFileViewer from '@/components/document-preview/csv-preview';
import { Button } from '@/components/ui/button';
import message from '@/components/ui/message';
// import styles from './index.less';

// TODO: The interface returns an incorrect content-type for the SVG.

const DocumentViewer = () => {
  const { id: documentId } = useParams();
  const [currentQueryParameters] = useSearchParams();
  const ext = currentQueryParameters.get('ext');
  const resource =
    currentQueryParameters.get('resource') === 'files' ? 'files' : 'document';
  const api =
    resource === 'files'
      ? `${restAPIv1}/files/${documentId}`
      : `${restAPIv1}/documents/${documentId}/preview`;
  // request.head

  const { t } = useTranslation();

  const handleDownload = useCallback(async () => {
    if (!documentId) return;
    try {
      const response = await request(api, {
        method: 'GET',
        responseType: 'blob',
      });
      const filename =
        parseContentDispositionFilename(
          response.response.headers.get('content-disposition') ?? undefined,
        ) || (ext ? `${documentId}.${ext}` : documentId);
      downloadFileFromBlob(response.data, filename);
    } catch {
      message.error(t('message.failed'));
    }
  }, [api, documentId, ext, t]);

  const hasPreview =
    Images.includes(ext!) ||
    [
      'html',
      'htm',
      'eml',
      'md',
      'mdx',
      'txt',
      'epub',
      'pdf',
      'xlsx',
      'xls',
      'csv',
      'doc',
      'docx',
      'ppt',
      'pptx',
      'dwg',
      'dxf',
      'vsd',
      'vsdx',
    ].includes(ext ?? '');

  return (
    <section className="w-full h-full">
      {Images.includes(ext!) && (
        <div className="flex w-full h-full items-center justify-center">
          {/* <Image src={api} preview={false}></Image> */}
          <ImagePreviewer className="w-full !h-dvh p-5" url={api} />
        </div>
      )}
      {(ext === 'html' || ext === 'htm') && (
        <HtmlPreviewer className="!h-dvh" url={api} />
      )}

      {ext === 'eml' && <EmlPreviewer className="!h-dvh" url={api} />}

      {(ext === 'md' || ext === 'mdx') && (
        <Md url={api} className="!h-dvh p-5"></Md>
      )}
      {ext === 'txt' && <TxtPreviewer url={api}></TxtPreviewer>}

      {ext === 'epub' && (
        <EpubPreviewer url={api} className="!h-dvh p-5"></EpubPreviewer>
      )}

      {ext === 'pdf' && (
        <PdfPreview url={api} className="!h-dvh p-5"></PdfPreview>
      )}
      <CadPreview className="!h-dvh p-5" fileType={ext ?? ''} url={api} />
      <VisioPreview className="!h-dvh p-5" fileType={ext ?? ''} url={api} />
      {(ext === 'xlsx' || ext === 'xls') && (
        <ExcelCsvPreviewer url={api}></ExcelCsvPreviewer>
      )}
      {ext === 'csv' && (
        <section className="m-1">
          <CSVFileViewer url={api} />
        </section>
      )}

      {ext === 'docx' && <DocPreviewer url={api}></DocPreviewer>}

      {(ext === 'ppt' || ext === 'pptx') && (
        <PptPreviewer url={api} className="!h-dvh p-5"></PptPreviewer>
      )}
      {!hasPreview && (
        <div className="flex h-full items-center justify-center">
          <Button variant="link" onClick={handleDownload}>
            {t('common.downloadFile')}
          </Button>
        </div>
      )}
    </section>
  );
};

export default DocumentViewer;
