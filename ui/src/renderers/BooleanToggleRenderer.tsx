import React from "react";
import {
  ControlProps,
  isBooleanControl,
  rankWith,
} from "@jsonforms/core";
import { withJsonFormsControlProps } from "@jsonforms/react";

export const booleanToggleTester = rankWith(5, isBooleanControl);

const Component = ({
  id,
  data,
  label,
  description,
  errors,
  enabled,
  visible,
  path,
  handleChange,
}: ControlProps) => {
  if (visible === false) return null;

  const checked = Boolean(data);
  const inputId = id || `ask-bool-${path || "field"}`;
  const hasError = Boolean(errors && errors.trim());

  return (
    <div className="control ask-toggle-control">
      <label className="ask-toggle-row" htmlFor={inputId}>
        <span className="ask-toggle-text">
          <span className="ask-toggle-label">{label}</span>
          {description ? (
            <span className="ask-toggle-desc">{description}</span>
          ) : null}
        </span>
        <span className="ask-switch">
          <input
            id={inputId}
            type="checkbox"
            role="switch"
            checked={checked}
            disabled={!enabled}
            onChange={(e) => handleChange(path, e.target.checked)}
          />
          <span className="ask-switch-track" aria-hidden="true">
            <span className="ask-switch-thumb" />
          </span>
        </span>
      </label>
      {hasError ? <div className="validation">{errors}</div> : null}
    </div>
  );
};

export const BooleanToggleRenderer = withJsonFormsControlProps(Component);
