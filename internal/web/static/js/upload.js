// Disable the upload button while the file is sent and processed, so a large
// upload is not submitted twice. The form works without this script.
(function () {
  "use strict";
  var form = document.getElementById("upload-form");
  if (!form) return;
  form.addEventListener("submit", function () {
    var button = form.querySelector("button[type=submit]");
    if (button) {
      button.disabled = true;
      button.textContent = "Uploading and processing…";
    }
    var status = document.getElementById("upload-status");
    if (status) status.hidden = false;
  });
})();
