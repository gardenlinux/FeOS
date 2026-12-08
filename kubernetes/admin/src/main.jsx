// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

import React from 'react';
import { createRoot } from 'react-dom/client';
import App from './App.jsx';
import { UpdateNote } from './components.jsx';
import './styles.css';

// The theme before the first render (the page's policy allows no inline
// script); storage may be unavailable.
try { document.documentElement.dataset.theme = localStorage.getItem('feos-admin-theme') || 'dark'; } catch { /* dark */ }

createRoot(document.getElementById('root')).render(<><App /><UpdateNote /></>);
