import { StrictMode } from 'react';
import { createRoot } from 'react-dom/client';
import './index.css';
import App from './App.tsx';
import { applyTypographyToDocument, loadTypographySettings } from './services/typography';

// 首次渲染前同步应用用户字体与缩放偏好，避免启动闪烁
applyTypographyToDocument(loadTypographySettings());

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <App />
  </StrictMode>
);
