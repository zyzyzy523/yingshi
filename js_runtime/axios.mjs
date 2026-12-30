import modules from './vendor/catpaw.cjs';
export const {
  Axios, AxiosError, AxiosHeaders, Cancel, CancelToken, CanceledError, HttpStatusCode,
  VERSION, all, formToJSON, getAdapter, isAxiosError, isCancel, mergeConfig, spread, toFormData
} = modules.axios;
export default modules.axios;
