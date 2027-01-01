// Run by T3 Code's bundled Electron in place of the app: succeeds only when
// Electron can encrypt and decrypt with a key from the desktop keyring.
const { app, safeStorage } = require("electron");

function check() {
  const backend = safeStorage.getSelectedStorageBackend();
  if (backend !== "gnome_libsecret") return `the selected backend is ${backend}`;
  if (!safeStorage.isEncryptionAvailable()) return "encryption is not available";
  const text = "t3code";
  if (safeStorage.decryptString(safeStorage.encryptString(text)) !== text) {
    return "the decrypted text differs";
  }
  return null;
}

app.whenReady().then(() => {
  let problem;
  try {
    problem = check();
  } catch (error) {
    problem = String(error);
  }
  console.log(problem === null ? "safe storage works" : `safe storage: ${problem}`);
  app.exit(problem === null ? 0 : 1);
});
