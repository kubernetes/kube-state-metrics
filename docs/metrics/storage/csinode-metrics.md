# CSINode Metrics

| Metric name                             | Metric type | Description                                                                                                               | Labels/tags                                                    | Status       |
| --------------------------------------- | ----------- | ------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------- | ------------ |
| kube_csinode_created                    | Gauge       | Unix creation timestamp                                                                                                   | `node`=&lt;node-name&gt;                                       | EXPERIMENTAL |
| kube_csinode_driver_info                | Gauge       | Information about a CSI driver registered on a node                                                                       | `node`=&lt;node-name&gt; <br> `driver`=&lt;csi-driver-name&gt; | EXPERIMENTAL |
| kube_csinode_driver_allocatable_volumes | Gauge       | Maximum number of unique volumes supported by a CSI driver on a node. Not reported if the driver does not specify a limit | `node`=&lt;node-name&gt; <br> `driver`=&lt;csi-driver-name&gt; | EXPERIMENTAL |
