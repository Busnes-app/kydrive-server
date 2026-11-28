import { File, FileArchive, FileAudio, FileCode, FileImage, FileSpreadsheet, FileText, FileVideo, Folder, PenTool, Presentation } from 'lucide-react';
import type { LucideIcon } from 'lucide-react';
import { extension } from './client';

const kinds: [LucideIcon, string[]][] = [
  [FileImage, ['png', 'jpg', 'jpeg', 'gif', 'webp', 'bmp', 'svg', 'heic', 'tif', 'tiff']],
  [FileText, ['pdf', 'docx', 'doc', 'odt', 'rtf', 'md', 'markdown', 'txt', 'log']],
  [FileSpreadsheet, ['xlsx', 'xls', 'ods', 'csv', 'tsv']],
  [Presentation, ['pptx', 'ppt', 'odp', 'key']],
  [PenTool, ['excalidraw']],
  [FileAudio, ['mp3', 'wav', 'ogg', 'oga', 'm4a', 'flac']],
  [FileVideo, ['mp4', 'webm', 'mov', 'mkv', 'ogv']],
  [FileArchive, ['zip', 'gz', 'tgz', '7z', 'rar', 'tar']],
  [FileCode, ['html', 'htm', 'css', 'js', 'ts', 'json', 'xml', 'yaml', 'yml', 'go', 'py', 'sh']],
];

export function iconFor(name: string): LucideIcon {
  const ext = extension(name);
  return kinds.find(([, exts]) => exts.includes(ext))?.[0] ?? File;
}

// FileIcon shows a file's type icon.
export function FileIcon({ file }: { file: { name: string } }) {
  const Icon = iconFor(file.name);
  return <Icon className="drive-file-icon" aria-hidden="true" />;
}

export function FolderIcon() {
  return <Folder className="drive-file-icon folder" aria-hidden="true" />;
}
