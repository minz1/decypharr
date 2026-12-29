import { bootPage, byId } from "#ui/lib/common/dom";
import { bindDownloadPage } from "#ui/lib/download/page";

bootPage("download", () => {
  const debrid = document.querySelector("#debrid");
  bindDownloadPage({
    form: byId("downloadForm", HTMLFormElement),
    magnetURI: byId("magnetURI", HTMLTextAreaElement),
    torrentFiles: byId("torrentFiles", HTMLInputElement),
    nzbURL: byId("nzbURL", HTMLTextAreaElement),
    nzbFile: byId("nzbFile", HTMLInputElement),
    category: byId("category", HTMLSelectElement),
    downloadAction: byId("downloadAction", HTMLSelectElement),
    downloadUncached: byId("downloadUncached", HTMLSelectElement),
    rmTrackerUrls: byId("rmTrackerUrls", HTMLInputElement),
    debrid: debrid instanceof HTMLSelectElement ? debrid : undefined,
    submit: byId("submitDownload", HTMLButtonElement),
  });
});
