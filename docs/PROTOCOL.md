# Protocol and data model

Each unary `perception.v1.Detector/Infer` call carries 1–32 frames. Each frame has a positive ID unique within its batch, a positive Unix capture timestamp in nanoseconds, dimensions up to 256 × 256, tightly packed row-major GRAY8 bytes, and six finite IMU values. Acceleration is measured in m/s² and angular velocity in rad/s. The Python server caps gRPC messages at 4 MiB. [Protobuf definition](../proto/sidecar/perception.proto)

A successful reply contains one result per input ID, including empty detections. Boxes use half-open pixel bounds and scores in [0, 1]. The Go client validates IDs, labels, bounds and scores before crediting the batch. A malformed reply fails the entire batch. The CLI reports one representative box and the total detection count. Priority scheduling and concurrent workers can change completion order.
