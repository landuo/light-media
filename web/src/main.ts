import { createApp } from 'vue';
import App from './App.vue';
import './style.css';
import { reportFrontendError } from './frontend-errors';
import { pluginUI } from './plugin-ui';
import './forms.css';
const app = createApp(App);
app.use(pluginUI);
// Keep the fixed-classification report, and leave the actual error in the
// console: a rendered page that silently turns blank is undiagnosable otherwise.
app.config.errorHandler = (error, _instance, info) => {
  console.error('[vue-render]', info, error);
  reportFrontendError('VUE_RENDER_ERROR');
};
window.addEventListener('unhandledrejection', () => reportFrontendError('UNHANDLED_REJECTION'));
window.addEventListener('error', () => reportFrontendError('SCRIPT_ERROR'));
app.mount('#app');
