import "./firebaseApp.js";
import { getAuth, onAuthStateChanged, signInWithPopup, GoogleAuthProvider } from "https://www.gstatic.com/firebasejs/10.14.1/firebase-auth.js";

const auth = getAuth();
const signInBtn = document.getElementById("signIn");
const errorEl = document.getElementById("authError");

function showError(msg) {
  errorEl.textContent = msg;
  errorEl.classList.remove("is-hidden");
}

onAuthStateChanged(auth, (user) => {
  if (user) {
    window.location.replace("/home");
  }
});

const signIn = async () => {
  errorEl.classList.add("is-hidden");
  signInBtn.disabled = true;
  const provider = new GoogleAuthProvider();
  try {
    await signInWithPopup(auth, provider);
    window.location.replace("/home");
  } catch (error) {
    signInBtn.disabled = false;
    if (error && error.code === "auth/popup-closed-by-user") {
      showError("Sign-in popup was closed. Click the button whenever you're ready to check in.");
      return;
    }
    if (error && error.code === "auth/popup-blocked") {
      showError("Your browser blocked the sign-in popup. Please allow popups for this site and try again.");
      return;
    }
    showError("Sign-in failed. Please try again in a moment.");
  }
};

signInBtn.addEventListener("click", signIn);
