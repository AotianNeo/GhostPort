package io.ghostport.app;

import android.content.Context;
import android.database.Cursor;
import android.net.Uri;
import android.provider.DocumentsContract;
import android.provider.OpenableColumns;

/**
 * Resolves Android Storage Access Framework (SAF) document URIs into real /sdcard/... paths
 * without requiring MANAGE_EXTERNAL_STORAGE.
 */
public final class ImagePickerHelper {
    private ImagePickerHelper() {}

    public static String resolveToRealPath(Context ctx, Uri uri) {
        if (uri == null) return null;
        if ("file".equalsIgnoreCase(uri.getScheme())) {
            return uri.getPath();
        }
        if ("content".equalsIgnoreCase(uri.getScheme())) {
            String authority = uri.getAuthority();
            if ("com.android.externalstorage.documents".equals(authority)) {
                String docId = DocumentsContract.getDocumentId(uri);
                if (docId != null) {
                    int idx = docId.indexOf(':');
                    if (idx > 0) {
                        String vol = docId.substring(0, idx);
                        String rel = docId.substring(idx + 1);
                        if ("primary".equalsIgnoreCase(vol)) {
                            return "/sdcard/" + rel;
                        }
                        return "/mnt/media_rw/" + vol + "/" + rel;
                    }
                }
            } else if ("com.android.providers.downloads.documents".equals(authority)) {
                String docId = DocumentsContract.getDocumentId(uri);
                if (docId != null) {
                    if (docId.startsWith("raw:")) {
                        return docId.substring(4);
                    }
                    if (docId.startsWith("msf:") || docId.startsWith("msd:")) {
                        String displayName = queryDisplayName(ctx, uri);
                        if (displayName != null && !displayName.isEmpty()) {
                            return "/sdcard/Download/" + displayName;
                        }
                    }
                }
                String displayName = queryDisplayName(ctx, uri);
                if (displayName != null && !displayName.isEmpty()) {
                    return "/sdcard/Download/" + displayName;
                }
            }
            // Generic fallback: try _data column
            try (Cursor c = ctx.getContentResolver().query(uri, new String[]{"_data"}, null, null, null)) {
                if (c != null && c.moveToFirst()) {
                    String data = c.getString(0);
                    if (data != null && data.startsWith("/")) return data;
                }
            } catch (Throwable ignored) {
            }
        }
        return null;
    }

    public static String resolveTreeToRealPath(Context ctx, Uri treeUri) {
        if (treeUri == null) return null;
        if ("file".equalsIgnoreCase(treeUri.getScheme())) {
            return treeUri.getPath();
        }
        if ("content".equalsIgnoreCase(treeUri.getScheme())) {
            String authority = treeUri.getAuthority();
            if ("com.android.externalstorage.documents".equals(authority)) {
                try {
                    String docId = DocumentsContract.getTreeDocumentId(treeUri);
                    if (docId != null) {
                        int idx = docId.indexOf(':');
                        if (idx > 0) {
                            String vol = docId.substring(0, idx);
                            String rel = docId.substring(idx + 1);
                            if ("primary".equalsIgnoreCase(vol)) {
                                return rel.isEmpty() ? "/sdcard" : ("/sdcard/" + rel);
                            }
                            return rel.isEmpty() ? ("/mnt/media_rw/" + vol) : ("/mnt/media_rw/" + vol + "/" + rel);
                        }
                    }
                } catch (Throwable ignored) {
                }
            }
        }
        return resolveToRealPath(ctx, treeUri);
    }

    private static String queryDisplayName(Context ctx, Uri uri) {
        try (Cursor c = ctx.getContentResolver().query(uri, new String[]{OpenableColumns.DISPLAY_NAME}, null, null, null)) {
            if (c != null && c.moveToFirst()) {
                return c.getString(0);
            }
        } catch (Throwable ignored) {
        }
        return null;
    }
}
