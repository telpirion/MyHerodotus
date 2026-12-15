import { initializeApp } from "https://www.gstatic.com/firebasejs/10.14.1/firebase-app.js";
import { firebaseConfig } from "/config.js";

const app = initializeApp(firebaseConfig);
export { app };
