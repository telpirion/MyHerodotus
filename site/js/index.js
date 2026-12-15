import "./firebaseApp.js";
import { getAuth, onAuthStateChanged, signOut } from "https://www.gstatic.com/firebasejs/10.14.1/firebase-auth.js";

const auth = getAuth();
let inFlight = false;

window.addEventListener("load", () => {
  const sendBtn = document.getElementById("send");
  const input = document.getElementById("userMsg");
  const signOutBtn = document.getElementById("signOut");

  sendBtn.addEventListener("click", processForm);
  input.addEventListener("keydown", (e) => {
    if (e.key === "Enter") {
      e.preventDefault();
      processForm();
    }
  });

  signOutBtn.addEventListener("click", async () => {
    await signOut(auth);
    window.location.replace("/");
  });

  onAuthStateChanged(auth, (user) => {
    if (!user) {
      window.location.replace("/?message=sign-in-required");
    }
  });

  document.querySelectorAll(".thumb").forEach((el) => {
    el.addEventListener("click", processRating);
  });
});

function setLoading(loading) {
  inFlight = loading;
  document.getElementById("send").disabled = loading;
  document.getElementById("userMsg").disabled = loading;
  document.querySelector("progress").classList.toggle("is-hidden", !loading);
  document.querySelector(".message-actual").classList.toggle("is-hidden", loading);
}

function setRatingButtonsEnabled(enabled) {
  document.querySelectorAll(".thumb").forEach((el) => {
    el.disabled = !enabled;
  });
}

async function getAuthHeaders() {
  const user = auth.currentUser;
  if (!user) {
    window.location.replace("/?message=sign-in-required");
    return null;
  }
  const idToken = await user.getIdToken();
  return {
    "Content-Type": "application/json",
    "Authorization": `Bearer ${idToken}`,
  };
}

async function processRating(e) {
  const botMessage = document.querySelector(".message-actual");
  const documentID = botMessage.dataset.document;
  if (!documentID) {
    return;
  }
  const rating = e.currentTarget.getAttribute("id");
  const headers = await getAuthHeaders();
  if (!headers) {
    return;
  }

  try {
    const resp = await fetch("/rateResponse", {
      method: "POST",
      headers,
      body: JSON.stringify({ rating, document: documentID }),
    });
    if (resp.status === 401) {
      window.location.replace("/?message=session-expired");
      return;
    }
    if (!resp.ok) {
      return;
    }
    const toast = document.querySelector(".notification");
    toast.classList.add("toast");
    toast.classList.remove("toast-hide");
    window.setTimeout(() => {
      toast.classList.add("toast-hide");
      toast.classList.remove("toast");
    }, 4000);
  } catch (_) {
    // Ignore transient rating network errors.
  }
}

async function processForm() {
  if (inFlight) {
    return;
  }
  const input = document.getElementById("userMsg");
  const message = input.value.trim();
  if (!message) {
    return;
  }

  const headers = await getAuthHeaders();
  if (!headers) {
    return;
  }

  const selection = document.getElementById("modelSelect");
  const model = selection.value;
  const botMessage = document.querySelector(".message-actual");

  setLoading(true);
  setRatingButtonsEnabled(false);

  try {
    const resp = await fetch("/home", {
      method: "POST",
      headers,
      body: JSON.stringify({ model, message }),
    });
    if (resp.status === 401) {
      window.location.replace("/?message=session-expired");
      return;
    }
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok) {
      botMessage.textContent = data.error || "Whoops! Something went wrong. Please try again.";
      delete botMessage.dataset.document;
      return;
    }
    const reply = data && data.Message && typeof data.Message.Message === "string"
      ? data.Message.Message
      : "No response received.";
    const docID = data && data.Message && typeof data.Message.DocumentID === "string"
      ? data.Message.DocumentID
      : "";

    botMessage.innerHTML = DOMPurify.sanitize(marked.parse(reply));
    if (docID) {
      botMessage.dataset.document = docID;
      setRatingButtonsEnabled(true);
    } else {
      delete botMessage.dataset.document;
    }
    input.value = "";
  } catch (_) {
    botMessage.textContent = "Whoops! Could not reach Herodotus right now. Please try again.";
    delete botMessage.dataset.document;
  } finally {
    setLoading(false);
    input.focus();
  }
}
